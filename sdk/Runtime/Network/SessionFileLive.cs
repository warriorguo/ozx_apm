using System;
using System.Collections.Generic;
using System.Globalization;
using System.IO;
using System.Security.Cryptography;
using System.Text;
using System.Threading;
using OzxApm.Core;
using OzxApm.Models;
using OzxApm.Utils;

namespace OzxApm.Network
{
    /// <summary>
    /// Live recordings (APM-28, ApmSessionFiles.Sync): a session directory sent
    /// while the game still writes it, so that a game killed in the middle and
    /// never started again leaves on the server what it had sent.
    ///
    /// Sync only marks the directory (<see cref="LiveHandle"/>); the worker then
    /// compares the files' sizes with what the server has (persisted per file) and
    /// sends what was added as one segment: a zip whose entries are named
    /// "&lt;offset&gt;/&lt;session&gt;/&lt;path&gt;". A *.jsonl file is cut at its last
    /// complete line until the recording is closed. The segment and what it covers
    /// are on disk before it is sent, and exactly it is sent again when the answer
    /// was lost. Upload on the directory closes the recording: the worker copies the
    /// directory (the game may delete it from then on), the rest is sent, then every file's size and SHA-256, and the server answers "complete" or
    /// that files differ. Whenever the two sides disagree everything is sent again
    /// from offset 0, which replaces the files: there is no other recovery.
    /// If the server refuses a recording as live, closing it uploads it whole.
    /// </summary>
    internal sealed partial class SessionFileUploader
    {
        private const int MaxSegmentFiles = 2000;
        private const int MaxFinishAttempts = 3;
        /// <summary>The server's limit: a larger directory is not copied, it will be zipped whole.</summary>
        private const long MaxLiveRawBytes = 32L * 1024 * 1024;
        /// <summary>How long a Sync waits for its directory to be made.</summary>
        private const long DirectoryWaitMs = 10 * 60 * 1000;
        private const string CopySuffix = ".copy";
        /// <summary>Recordings remembered on disk after they completed (Upload of one again is not a second copy).</summary>
        private const int MaxRemembered = 100;

        /// <summary>A live recording as the callers' threads see it.</summary>
        internal sealed class LiveHandle
        {
            public string Id;
            public string Name;
            public volatile string Directory;
            /// <summary>Sync or Upload was called since the worker last looked.</summary>
            public volatile bool Dirty;
            /// <summary>The worker has not finished with what it found.</summary>
            public volatile bool Busy;
            /// <summary>Upload was called: the directory is complete.</summary>
            public volatile bool Closing;
            /// <summary>Nothing can be sent now (offline, mobile data, backing off).</summary>
            public volatile bool Waiting;
            public volatile SessionUploadState State;
            /// <summary>Size of the directory when it completed.</summary>
            public long DoneBytes;

            public bool Ended => State == SessionUploadState.Done || State == SessionUploadState.Failed;
            public bool HasWork => !Ended && (Dirty || Busy || Closing);
        }

        private readonly List<LiveHandle> _live = new List<LiveHandle>(); // under _lock
        private readonly ManualResetEvent _loaded = new ManualResetEvent(false);
        private readonly int _mainThreadId = Thread.CurrentThread.ManagedThreadId;

        private string SegmentPath(string id) => Path.Combine(_root, id + ".seg");

        private string CopyRoot(string id) => Path.Combine(_root, id + CopySuffix);

        /// <summary>Where the recording's files are read from.</summary>
        private string Source(SessionFileRecord r) => r.Copied ? Path.Combine(CopyRoot(r.Id), r.Recording) : r.Directory;

        // ---------------- callers' threads

        /// <summary>
        /// Any thread. Sends what was written to the directory since the last call;
        /// returns the recording's upload id, or null when refused.
        /// </summary>
        public string Sync(string directory, SessionUploadFacts facts)
        {
            if (!TryRecordingPath(directory, out string full, out string name))
                return null;
            WaitLoaded();
            LiveHandle h;
            lock (_lock)
            {
                h = FindLive(full, name);
                if (h == null)
                {
                    var r = NewRecord(full, name, facts);
                    r.Live = true;
                    h = r.Handle = new LiveHandle { Id = r.Id, Name = name, Directory = full, Busy = true };
                    _live.Add(h);
                    _incoming.Add(r);
                }
            }
            if (h.State == SessionUploadState.Failed)
                return null; // the reason was logged; Upload sends it whole when it is complete
            if (h.State == SessionUploadState.Done || h.Closing)
                return h.Id;
            RefreshReachabilityOnMainThread();
            h.Dirty = true;
            _hasWork = true;
            _wake.Set();
            if (_paused && Thread.CurrentThread.ManagedThreadId == _mainThreadId)
                FlushLive(PauseFlushMs); // called from the game's OnApplicationPause, after ours
            return h.Id;
        }

        /// <summary>Upload of a directory that was synced: closes the recording. Null: not a live one, upload it whole.</summary>
        private string CloseLive(string full, string name)
        {
            WaitLoaded();
            lock (_lock)
            {
                var h = FindLive(full, name);
                if (h == null || h.State == SessionUploadState.Failed)
                    return null;
                if (h.State == SessionUploadState.Done)
                    return !Directory.Exists(full) || DirectoryBytes(full) == h.DoneBytes ? h.Id : null; // null: something was added since
                h.Closing = true;
                h.Dirty = true;
                return h.Id;
            }
        }

        /// <summary>The worker reads the earlier launch's state first (milliseconds): it may hold this directory.</summary>
        private void WaitLoaded()
        {
            if (_thread != null)
                _loaded.WaitOne(2000);
        }

        private LiveHandle FindLive(string full, string name)
        {
            for (int i = _live.Count - 1; i >= 0; i--)
            {
                var h = _live[i];
                if (h.Directory == full)
                    return h;
                // iOS moves the app's container on an update: same name, the old path is gone.
                if (h.Name == name && !Directory.Exists(h.Directory))
                {
                    h.Directory = full;
                    return h;
                }
            }
            return null;
        }

        private static long DirectoryBytes(string directory)
        {
            long total = 0;
            foreach (var f in SessionArchive.Snapshot(directory))
                total += f.Length;
            return total;
        }

        internal const int PauseFlushMs = 300;

        /// <summary>
        /// Main thread, when the app goes to the background: frames stop, so the
        /// request with the last segment would only start after resuming. Runs the
        /// requests here until everything is sent, nothing can be sent, or the time
        /// is up (a started request goes on without us; if its answer is lost the
        /// same segment is sent again). Returns at once without a live recording.
        /// </summary>
        public void FlushLive(int maxMs)
        {
            if (_thread == null || !_allowed())
                return;
            if (!AnyLiveUnended())
                return;
            RefreshReachability();
            var watch = System.Diagnostics.Stopwatch.StartNew();
            while (AnyLiveToSend() && watch.ElapsedMilliseconds < maxMs)
            {
                if (_reachabilityStale)
                    RefreshReachability();
                _http.Update(0f, false);
                Thread.Sleep(2);
            }
        }

        private bool AnyLiveUnended()
        {
            lock (_lock)
            {
                foreach (var h in _live)
                {
                    if (h.HasWork)
                        return true;
                }
            }
            return false;
        }

        private bool AnyLiveToSend()
        {
            lock (_lock)
            {
                foreach (var h in _live)
                {
                    if (h.HasWork && !h.Waiting)
                        return true;
                }
            }
            return false;
        }

        // ---------------- worker

        /// <summary>A live record of an earlier launch; false: too old or damaged, forget it.</summary>
        private bool LoadLive(SessionFileRecord r)
        {
            bool done = r.State == SessionUploadState.Done; // remembered whatever its age
            if (r.State == SessionUploadState.Failed || (!done && NowMs() - r.CreatedAtMs > (long)Math.Max(1, _config.SessionFileMaxAgeDays) * 86400000L))
                return false;
            r.Handle = new LiveHandle
            {
                Id = r.Id, Name = r.Recording, Directory = r.Directory, State = r.State, Closing = r.Closing, DoneBytes = r.RawBytes,
                Dirty = !done, Busy = !done // what was written before the kill
            };
            lock (_lock)
                _live.Add(r.Handle);
            if (!done)
                _records.Add(r);
            return true;
        }

        /// <summary>Worker, after loading: only the newest completed recordings stay remembered.</summary>
        private void ForgetOldLive(List<SessionFileRecord> done)
        {
            done.Sort((a, b) => b.CreatedAtMs.CompareTo(a.CreatedAtMs));
            for (int i = MaxRemembered; i < done.Count; i++)
            {
                DeleteFiles(done[i].Id);
                lock (_lock)
                    _live.Remove(done[i].Handle);
            }
        }

        private void StepLive(SessionFileRecord r)
        {
            var h = r.Handle;
            h.Waiting = false;
            r.Directory = h.Directory;
            if (r.Copied && !Directory.Exists(Source(r)))
                r.Copied = false;
            if (r.Closing && !r.Copied && Directory.Exists(r.Directory))
                CopyDirectory(r);
            if (r.PendingSha == null && !Directory.Exists(Source(r)))
            {
                if (r.State == SessionUploadState.Queued && !r.Closing && NowMs() - r.CreatedAtMs < DirectoryWaitMs)
                {
                    Wait(r, 2000); // the game has not made it yet
                    return;
                }
                Finish(r, SessionUploadState.Failed, "the directory does not exist (any more)");
                return;
            }
            if (r.State == SessionUploadState.Queued)
            {
                if (SessionJsonReady(r) && NetworkReady(r))
                    CreateLive(r);
                return;
            }
            if (r.PendingSha == null)
            {
                h.Busy = true; // before Dirty is cleared: HasWork never drops in between
                h.Dirty = false;
                if (!BuildSegment(r))
                {
                    if (h.Ended)
                        return;
                    if (!r.Closing)
                        h.Busy = false;
                    else if (NetworkReady(r))
                        FinishLive(r);
                    return;
                }
            }
            if (NetworkReady(r))
                SendSegment(r);
        }

        /// <summary>
        /// The complete directory as it is now, so that it can wait for the Wi-Fi
        /// after the game deleted its own (AiTelemetry keeps a number of sessions).
        /// </summary>
        private void CopyDirectory(SessionFileRecord r)
        {
            var files = SessionArchive.Snapshot(r.Directory);
            long raw = 0;
            foreach (var f in files)
                raw += f.Length;
            if (raw > MaxLiveRawBytes || StoredBytes() + raw > _config.MaxSessionFileStorageBytes)
                return;
            string root = CopyRoot(r.Id);
            try
            {
                TryDeleteDirectory(root);
                Directory.CreateDirectory(Path.Combine(root, r.Recording));
                foreach (var f in files)
                {
                    if (Cancelled())
                        throw new OperationCanceledException();
                    string path = Path.Combine(root, f.Name);
                    Directory.CreateDirectory(Path.GetDirectoryName(path));
                    using (var input = new FileStream(f.FullPath, FileMode.Open, FileAccess.Read, FileShare.ReadWrite | FileShare.Delete))
                    using (var output = new FileStream(path, FileMode.Create, FileAccess.Write))
                    {
                        for (long left = f.Length; left > 0;)
                        {
                            int n = (int)Math.Min(_buffer.Length, left);
                            ReadFully(input, n);
                            output.Write(_buffer, 0, n);
                            left -= n;
                        }
                    }
                    File.SetLastWriteTime(path, f.Modified);
                }
            }
            catch (IOException ex)
            {
                // E.g. the disk is full: it is read from the game's directory.
                TryDeleteDirectory(root);
                ApmClient.Log(LogLevel.Info, $"Session files: {r.Recording} not copied: {ex.Message}");
                return;
            }
            r.Copied = true;
            r.Save(StatePath(r.Id));
        }

        private bool SessionJsonReady(SessionFileRecord r)
        {
            string path = Path.Combine(Source(r), "session.json");
            if (File.Exists(path))
            {
                string text = ReadShared(path);
                if (r.Closing || text.TrimEnd().EndsWith("}", StringComparison.Ordinal))
                {
                    ResolveSession(r, text);
                    return true;
                }
            }
            else if (r.Closing)
            {
                Finish(r, SessionUploadState.Failed, "not an AiTelemetry session directory: no session.json");
                return false;
            }
            Wait(r, 2000); // the game has not written it (completely) yet
            return false;
        }

        private static string ReadShared(string path)
        {
            using (var s = new FileStream(path, FileMode.Open, FileAccess.Read, FileShare.ReadWrite | FileShare.Delete))
            using (var reader = new StreamReader(s, Encoding.UTF8))
                return reader.ReadToEnd();
        }

        private void CreateLive(SessionFileRecord r)
        {
            string sessionJson = ReadShared(Path.Combine(Source(r), "session.json"));
            if (Encoding.UTF8.GetByteCount(sessionJson) > MaxSessionJsonBytes)
                sessionJson = "";
            var sb = MetadataJson(r, sessionJson);
            sb.Length--; // the last pair's comma
            sb.Append('}');
            var job = Job("POST", _url + "/live", Math.Max(5, (int)_config.RequestTimeoutSeconds));
            job.Body = Encoding.UTF8.GetBytes(sb.ToString());
            job.ContentType = "application/json";
            if (!Exchange(r, job))
                return;
            if (job.Status != 200)
            {
                LiveRefused(r, job, "live create");
                return;
            }
            _failures = 0;
            if (JsonField(job.ResponseText, "status") == "complete")
            {
                Finish(r, SessionUploadState.Done, null);
                return;
            }
            int next = JsonInt(job.ResponseText, "next_segment", 0);
            if (next != r.Segments)
                StartOver(r, next);
            r.State = r.Handle.State = SessionUploadState.Recording;
            r.Save(StatePath(r.Id));
        }

        /// <summary>
        /// Writes what the server does not have yet into the segment file (at most
        /// one part's size) and records it as pending; false when there is nothing.
        /// </summary>
        private bool BuildSegment(SessionFileRecord r)
        {
            var files = SessionArchive.Snapshot(Source(r));
            string badName = FirstInvalidEntryName(files);
            if (badName != null)
            {
                Finish(r, SessionUploadState.Failed, $"the server would refuse the file name '{badName}' (no ':' or '\\', at most 512 bytes)");
                return false;
            }
            // The server wants session.json in the first segment.
            string sessionJson = r.Recording + "/session.json";
            int at = files.FindIndex(f => f.Name == sessionJson);
            if (at > 0)
            {
                var first = files[at];
                files.RemoveAt(at);
                files.Insert(0, first);
            }
            var entries = new List<SessionArchive.FileEntry>();
            var covers = new Dictionary<string, long>();
            long budget = ClampPart(_config.SessionFilePartBytes);
            foreach (var f in files)
            {
                if (budget <= 0 || entries.Count >= MaxSegmentFiles)
                    break;
                bool known = r.Sent.TryGetValue(f.Name, out long from) && f.Length >= from; // shorter: it was rewritten
                if (!known)
                    from = 0;
                else if (f.Length == from)
                    continue;
                long take = Math.Min(f.Length - from, budget);
                if (!r.Closing && take > 0 && f.Name.EndsWith(".jsonl", StringComparison.Ordinal))
                {
                    long lines = CompleteLines(f.FullPath, from, take);
                    if (lines == 0 && from + take == f.Length)
                        continue; // half a line: with the next call
                    if (lines > 0)
                        take = lines;
                }
                entries.Add(new SessionArchive.FileEntry
                {
                    FullPath = f.FullPath, Name = from.ToString(CultureInfo.InvariantCulture) + "/" + f.Name, Offset = from, Length = take, Modified = f.Modified
                });
                covers[f.Name] = from + take;
                budget -= take;
            }
            if (entries.Count == 0)
                return false;
            string path = SegmentPath(r.Id);
            var result = SessionArchive.Create(entries, path + ".tmp", _buffer, Cancelled);
            if (File.Exists(path))
                File.Delete(path);
            File.Move(path + ".tmp", path);
            r.Pending = covers;
            r.PendingSha = result.Sha256;
            r.PendingSize = result.Size;
            r.Save(StatePath(r.Id));
            return true;
        }

        /// <summary>How many of the bytes [from, from+count) end with a line feed (0: none does).</summary>
        private long CompleteLines(string path, long from, long count)
        {
            using (var s = new FileStream(path, FileMode.Open, FileAccess.Read, FileShare.ReadWrite | FileShare.Delete))
            {
                long end = from + count;
                while (end > from)
                {
                    int n = (int)Math.Min(_buffer.Length, end - from);
                    s.Seek(end - n, SeekOrigin.Begin);
                    ReadFully(s, n);
                    for (int i = n - 1; i >= 0; i--)
                    {
                        if (_buffer[i] == (byte)'\n')
                            return end - n + i + 1 - from;
                    }
                    end -= n;
                }
            }
            return 0;
        }

        private void ReadFully(Stream s, int count)
        {
            int got = 0;
            while (got < count)
            {
                int n = s.Read(_buffer, got, count - got);
                if (n <= 0)
                    throw new IOException("a file shrank while it was read");
                got += n;
            }
        }

        private void SendSegment(SessionFileRecord r)
        {
            string path = SegmentPath(r.Id);
            var file = new FileInfo(path);
            if (!file.Exists || file.Length != r.PendingSize)
            {
                DropPending(r); // built again; if the server has it, it says so
                r.Save(StatePath(r.Id));
                return;
            }
            var job = Job("PUT", _url + "/" + r.Id + "/segments/" + r.Segments.ToString(CultureInfo.InvariantCulture),
                Math.Max(30, (int)_config.RequestTimeoutSeconds * 4));
            job.BodyFile = path;
            job.ContentType = "application/zip";
            job.Headers = new List<string>(job.Headers) { "X-Apm-Device-Id", r.DeviceId ?? "", "X-Apm-Part-Sha256", r.PendingSha }.ToArray();
            long start = NowMs();
            if (!Exchange(r, job))
                return;
            if (job.Status != 200)
            {
                LiveRefused(r, job, "segment " + r.Segments);
                return;
            }
            _failures = 0;
            if (JsonField(job.ResponseText, "status") == "complete")
            {
                Finish(r, SessionUploadState.Done, null);
                return;
            }
            long size = r.PendingSize;
            Interlocked.Add(ref _bytesSent, size);
            foreach (var kv in r.Pending)
                r.Sent[kv.Key] = kv.Value;
            r.Size += size;
            r.Segments++;
            DropPending(r);
            r.Save(StatePath(r.Id));
            PaceAfter(size, start);
        }

        private void FinishLive(SessionFileRecord r)
        {
            var files = SessionArchive.Snapshot(Source(r));
            long raw = 0;
            var sb = new StringBuilder(128 + files.Count * 160);
            sb.Append('{');
            JsonPair(sb, "device_id", r.DeviceId);
            sb.Append("\"files\":[");
            for (int i = 0; i < files.Count; i++)
            {
                var f = files[i];
                if (!r.Sent.TryGetValue(f.Name, out long sent) || sent != f.Length)
                    return; // written meanwhile: the next step sends it
                if (i > 0)
                    sb.Append(',');
                sb.Append('{');
                JsonPair(sb, "path", f.Name);
                JsonPair(sb, "sha256", HashFile(f));
                sb.Append("\"size\":").Append(f.Length.ToString(CultureInfo.InvariantCulture)).Append('}');
                raw += f.Length;
            }
            sb.Append("]}");
            var job = Job("POST", _url + "/" + r.Id + "/finish", 120);
            job.Body = Encoding.UTF8.GetBytes(sb.ToString());
            job.ContentType = "application/json";
            if (!Exchange(r, job))
                return;
            if (job.Status == 200)
            {
                _failures = 0;
                r.FileCount = files.Count;
                r.RawBytes = raw;
                Finish(r, SessionUploadState.Done, null);
                return;
            }
            if (job.Status == 409 && ValueStart(job.ResponseText, "resend") >= 0)
            {
                // A file was rewritten without changing its size: send all again.
                if (++r.PackAttempts >= MaxFinishAttempts)
                {
                    UploadWhole(r, "the directory kept changing after Upload");
                    return;
                }
                StartOver(r, r.Segments);
                r.Save(StatePath(r.Id));
                return;
            }
            LiveRefused(r, job, "finish");
        }

        private string HashFile(SessionArchive.FileEntry f)
        {
            using (var sha = SHA256.Create())
            using (var s = new FileStream(f.FullPath, FileMode.Open, FileAccess.Read, FileShare.ReadWrite | FileShare.Delete))
            {
                long left = f.Length;
                while (left > 0)
                {
                    int n = (int)Math.Min(_buffer.Length, left);
                    ReadFully(s, n);
                    sha.TransformBlock(_buffer, 0, n, null, 0);
                    left -= n;
                }
                sha.TransformFinalBlock(_buffer, 0, 0);
                return SessionArchive.Hex(sha.Hash);
            }
        }

        private void DropPending(SessionFileRecord r)
        {
            r.Pending.Clear();
            r.PendingSha = null;
            r.PendingSize = 0;
            TryDelete(SegmentPath(r.Id));
        }

        /// <summary>Every file again from offset 0, from this segment number on.</summary>
        private void StartOver(SessionFileRecord r, int nextSegment)
        {
            r.Segments = nextSegment;
            r.Sent.Clear();
            DropPending(r);
        }

        private void LiveRefused(SessionFileRecord r, SessionHttpJob job, string what)
        {
            string code = JsonField(job.ResponseText, "reject_code");
            string message = JsonField(job.ResponseText, "error") ?? job.Error ?? ("HTTP " + job.Status);
            _lastError = $"{what}: HTTP {job.Status} {message}";
            if (job.Status >= 400 && job.Status < 500 && job.Status != 408 && job.Status != 429 && !string.IsNullOrEmpty(code))
            {
                string reason = $"refused by the server ({code}): {message}";
                bool whole;
                lock (_lock) // against CloseLive: it either sees Failed, or is seen here
                {
                    whole = r.Handle.Closing && code != "release_build";
                    if (!whole)
                        r.Handle.State = SessionUploadState.Failed;
                }
                if (whole)
                    UploadWhole(r, reason);
                else
                    Finish(r, SessionUploadState.Failed, reason);
                return;
            }
            if (job.Status == 400 && r.PendingSha != null)
            {
                // Not the bytes it should be (e.g. the file was damaged on disk): built again.
                DropPending(r);
                r.Save(StatePath(r.Id));
            }
            int next = job.Status == 409 ? JsonInt(job.ResponseText, "next_segment", -1) : -1;
            if (next >= 0)
            {
                StartOver(r, next);
                r.Save(StatePath(r.Id));
            }
            else if (job.Status == 404)
            {
                // Unknown to the server (deleted, or a server without this route).
                StartOver(r, 0);
                r.State = r.Handle.State = SessionUploadState.Queued;
                r.Save(StatePath(r.Id));
            }
            ApmClient.Log(LogLevel.Info, $"Session files: {r.Recording}: {_lastError}; retried later");
            Backoff(r, ParseRetryAfter(job.RetryAfter));
        }

        /// <summary>A complete recording that cannot be finished as live: uploaded whole, as another record.</summary>
        private void UploadWhole(SessionFileRecord r, string reason)
        {
            // On disk before the live record goes. A kill in between does this again:
            // the same id, so that it is not uploaded twice.
            var id = r.Id.ToCharArray();
            Array.Reverse(id);
            var whole = r.ForWholeUpload(new string(id), NowMs());
            whole.Save(StatePath(whole.Id));
            if (r.Copied)
            {
                TryDeleteDirectory(CopyRoot(whole.Id));
                Directory.Move(CopyRoot(r.Id), CopyRoot(whole.Id));
            }
            if (_records.RemoveAll(x => x.Id == whole.Id) == 0)
                Interlocked.Increment(ref _pendingCount);
            _records.Add(whole);
            Finish(r, SessionUploadState.Failed, reason + "; uploading it whole");
        }

        private void Wait(SessionFileRecord r, long ms)
        {
            if (r.Handle != null)
                r.Handle.Waiting = true;
            _notBefore[r.Id] = NowMs() + ms;
        }

        /// <summary>The integer value of "key", or the default.</summary>
        internal static int JsonInt(string text, string key, int missing)
        {
            int i = ValueStart(text, key);
            if (i < 0)
                return missing;
            int end = i;
            while (end < text.Length && text[end] >= '0' && text[end] <= '9')
                end++;
            return int.TryParse(text.Substring(i, end - i), NumberStyles.None, CultureInfo.InvariantCulture, out int value) ? value : missing;
        }
    }
}
