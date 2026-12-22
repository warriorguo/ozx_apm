using System;
using System.Collections.Generic;
using System.IO;
using System.Linq;
using System.Text;
using System.Threading;
using NUnit.Framework;
using UnityEngine;
using OzxApm.Core;
using OzxApm.Network;

namespace OzxApm.Tests
{
    /// <summary>APM-28: a session directory sent while it is recorded (Sync), closed with Upload.</summary>
    public partial class SessionFileUploaderTests
    {
        private static void Append(string dir, string file, string text) => File.AppendAllText(Path.Combine(dir, file), text);

        /// <summary>The server's files are the directory's.</summary>
        private static void AssertSame(FakeSessionServer server, string id, string dir)
        {
            var want = SessionDirs.Files(dir);
            lock (server.Lock)
            {
                var got = server.LiveFiles[id];
                CollectionAssert.AreEquivalent(want.Keys, got.Keys);
                foreach (var kv in want)
                    CollectionAssert.AreEqual(kv.Value, got[kv.Key], kv.Key);
            }
        }

        private static bool Same(FakeSessionServer server, string id, string dir)
        {
            var want = SessionDirs.Files(dir);
            lock (server.Lock)
                return server.LiveFiles.TryGetValue(id, out var got) && got.Count == want.Count && want.All(kv => got.TryGetValue(kv.Key, out var c) && c.SequenceEqual(kv.Value));
        }

        private static int Count(FakeSessionServer server, string part)
        {
            lock (server.Lock)
                return server.Requests.Count(r => r.Url.Contains(part));
        }

        [Test]
        public void Live_SyncSendsOnlyWhatWasAdded_UploadCompletes()
        {
            var server = new FakeSessionServer();
            var u = NewUploader(server);
            string dir = SessionDirs.Make(_root, "2026-12-22_100000", 40 * 1024);
            string id = u.Sync(dir, Facts());
            Assert.IsNotNull(id);
            RunUntil(u, () => Same(server, id, dir));
            Assert.AreEqual(SessionUploadState.Recording, Info(u, id).State);
            int first = server.Segments[id][0].Length;

            // The next room: a new file, a few lines.
            Append(dir, "playermovement.jsonl", "{\"t\":40.0,\"ev\":\"room_enter\"}\n");
            Directory.CreateDirectory(Path.Combine(dir, "room02_x"));
            Append(dir, "room02_x/worm_event.jsonl", "{\"ev\":\"spawn\"}\n");
            Assert.AreEqual(id, u.Sync(dir, Facts()));
            RunUntil(u, () => Same(server, id, dir));
            Assert.AreEqual(2, server.Segments[id].Count);
            Assert.Less(server.Segments[id][1].Length, first / 10, "only what was added");

            // Nothing new: nothing sent, and nothing to do per frame.
            int requests = server.Requests.Count;
            u.Sync(dir, Facts());
            RunFor(u, 300);
            Assert.AreEqual(requests, server.Requests.Count);

            Append(dir, "playermovement.jsonl", "{\"t\":41.0,\"ev\":\"died\"}\n");
            Assert.AreEqual(id, u.Enqueue(dir, Facts()), "Upload closes the same recording");
            RunUntil(u, () => Is(u, id, SessionUploadState.Done));
            Assert.IsTrue(server.Finished.Contains(id));
            AssertSame(server, id, dir);
            string created = server.Created[id];
            Assert.AreEqual("1761000000000_a10a10a1", SessionFileUploader.JsonField(created, "session_id"), "session.json's apmSessionId");
            Assert.AreEqual("2026-12-22_100000", SessionFileUploader.JsonField(created, "recording_name"));

            // Repeated calls make no second record.
            Assert.AreEqual(id, u.Sync(dir, Facts()));
            Assert.AreEqual(id, u.Enqueue(dir, Facts()));
            RunFor(u, 200);
            Assert.AreEqual(1, server.Created.Count);
            Assert.AreEqual(0, u.Pending);
        }

        [Test]
        public void Live_KilledAndStartedAgain_ContinuesTheSameRecording()
        {
            var server = new FakeSessionServer();
            string dir = SessionDirs.Make(_root, "s_kill", 10 * 1024);
            var u = NewUploader(server);
            string id = u.Sync(dir, Facts());
            RunUntil(u, () => Same(server, id, dir));
            // The segment arrives, its answer is lost, the game is killed.
            Append(dir, "encounter.jsonl", "{\"ev\":\"lost answer\"}\n");
            server.Override(j => j.Url.Contains("/segments/1"), FakeSessionServer.Offline);
            u.Sync(dir, Facts());
            RunUntil(u, () => Count(server, "/segments/1") == 1);
            u.Shutdown(2000);
            Append(dir, "encounter.jsonl", "{\"ev\":\"after\"}\n{\"half\":");

            var again = NewUploader(server);
            RunUntil(again, () => { lock (server.Lock) return server.Segments[id].Count == 3; });
            Assert.IsFalse(Same(server, id, dir), "half a line waits for the end");
            Assert.IsFalse(server.Finished.Contains(id), "only the game says that it is complete");
            again.Shutdown(2000);

            // The launch after that: the game uploads what it finds.
            var third = NewUploader(server);
            Assert.AreEqual(id, third.Enqueue(dir, Facts()));
            RunUntil(third, () => Is(third, id, SessionUploadState.Done));
            AssertSame(server, id, dir);
            third.Shutdown(2000);
            var fourth = NewUploader(server);
            Assert.AreEqual(id, fourth.Enqueue(dir, Facts()), "remembered as complete");
            RunFor(fourth, 200);
            Assert.AreEqual(1, server.Created.Count, "one record");
            Append(dir, "encounter.jsonl", "}\n");
            Assert.AreNotEqual(id, fourth.Enqueue(dir, Facts()), "a directory that changed since is a new upload");
        }

        [Test]
        public void Live_LinesAreNotCut_LargeFilesTakeSeveralSegments()
        {
            var server = new FakeSessionServer();
            string dir = SessionDirs.Make(_root, "s_large", 300 * 1024); // more than four 64 KB segments
            var u = NewUploader(server);
            string id = u.Sync(dir, Facts());
            RunUntil(u, () => Same(server, id, dir));
            Assert.Greater(server.Segments[id].Count, 4);
            foreach (var segment in server.Segments[id])
            {
                foreach (var kv in SessionDirs.Unzip(segment).Where(e => e.Key.EndsWith(".jsonl")))
                    Assert.AreEqual((byte)'\n', kv.Value.Last(), kv.Key);
            }
        }

        [Test]
        public void Live_RewrittenFiles_AreRepaired()
        {
            var server = new FakeSessionServer();
            string dir = SessionDirs.Make(_root, "s_rewritten", 0);
            var u = NewUploader(server);
            string id = u.Sync(dir, Facts());
            RunUntil(u, () => Same(server, id, dir));
            File.WriteAllText(Path.Combine(dir, "level.json"), "{}"); // shorter: seen at once
            File.Delete(Path.Combine(dir, "runstart.jsonl"));          // dropped when it is complete
            string session = Path.Combine(dir, "session.json");
            File.WriteAllText(session, File.ReadAllText(session).Replace("Gameplay", "gameplay")); // same size: seen by the checksum
            Assert.AreEqual(id, u.Enqueue(dir, Facts()));
            RunUntil(u, () => Is(u, id, SessionUploadState.Done));
            AssertSame(server, id, dir);
            Assert.AreEqual(2, Count(server, "/finish"));
        }

        [Test]
        public void Live_ServerForgotOrIsOutOfStep_SendsEverythingAgain()
        {
            var server = new FakeSessionServer();
            string dir = SessionDirs.Make(_root, "s_forgot", 0);
            var u = NewUploader(server);
            string id = u.Sync(dir, Facts());
            RunUntil(u, () => Same(server, id, dir));
            lock (server.Lock)
            {
                server.Segments.Remove(id); // deleted there
                server.LiveFiles.Remove(id);
            }
            Append(dir, "encounter.jsonl", "{\"a\":1}\n");
            u.Sync(dir, Facts());
            RunUntil(u, () => { Interlocked.Add(ref _clockOffset, 1000); return Same(server, id, dir); });
            lock (server.Lock)
                server.Segments[id].Add(new byte[0]); // the server is ahead
            Append(dir, "encounter.jsonl", "{\"a\":2}\n");
            u.Sync(dir, Facts());
            RunUntil(u, () => { Interlocked.Add(ref _clockOffset, 1000); return Same(server, id, dir); });
        }

        [Test]
        public void Live_RefusedAsLive_IsUploadedWholeWhenComplete()
        {
            var server = new FakeSessionServer();
            string dir = SessionDirs.Make(_root, "s_refused", 0);
            var u = NewUploader(server);
            string id = u.Sync(dir, Facts());
            RunUntil(u, () => Same(server, id, dir));
            server.Override(j => j.Url.Contains("/segments/"), FakeSessionServer.Answer(413, "{\"error\":\"big\",\"reject_code\":\"too_large\"}"));
            Append(dir, "encounter.jsonl", "{\"a\":1}\n");
            u.Sync(dir, Facts());
            RunUntil(u, () => Is(u, id, SessionUploadState.Failed));
            Assert.IsNull(u.Sync(dir, Facts()));
            string whole = u.Enqueue(dir, Facts());
            Assert.AreNotEqual(id, whole);
            RunUntil(u, () => Is(u, whole, SessionUploadState.Done));

            // Refused only at the end: the same without a call.
            string dir2 = SessionDirs.Make(_root, "s_refused2", 0);
            string id2 = u.Sync(dir2, Facts());
            RunUntil(u, () => Same(server, id2, dir2));
            server.Override(j => j.Url.EndsWith("/finish"), FakeSessionServer.Answer(422, "{\"error\":\"bad\",\"reject_code\":\"invalid_archive\"}"));
            u.Enqueue(dir2, Facts());
            RunUntil(u, () => { lock (server.Lock) return server.Complete.Count == 2; });
            RunUntil(u, () => u.Pending == 0);
            CollectionAssert.AreEquivalent(SessionDirs.Files(dir2).Keys, SessionDirs.Unzip(server.Complete.Last().Value).Keys);
        }

        [Test]
        public void Live_WaitsForWifiAndConsent_ClearForgets()
        {
            var server = new FakeSessionServer();
            string dir = SessionDirs.Make(_root, "s_wifi", 0);
            _reach = NetworkReachability.ReachableViaCarrierDataNetwork;
            var u = NewUploader(server);
            u.Update(100f, false); // reads the network state once there is work
            string id = u.Sync(dir, Facts());
            u.Update(200f, false);
            RunFor(u, 200);
            Assert.AreEqual(0, server.Requests.Count, "mobile data");
            _reach = NetworkReachability.ReachableViaLocalAreaNetwork;
            u.Update(400f, false);
            Interlocked.Add(ref _clockOffset, 60000);
            RunUntil(u, () => Same(server, id, dir));

            _allowed = false;
            u.Clear();
            RunFor(u, 200);
            Assert.AreEqual(0, Directory.GetFiles(Queue).Length);
            Assert.IsTrue(File.Exists(Path.Combine(dir, "session.json")), "the recording is the game's");
            _allowed = true;
            u.WakeForTests();
            string next = u.Sync(dir, Facts());
            Assert.AreNotEqual(id, next);
            RunUntil(u, () => Same(server, next, dir));
        }

        [Test]
        public void Live_WaitsForSessionJson_DoesNotCountAsPending()
        {
            var server = new FakeSessionServer();
            var config = Config();
            config.MaxPendingSessionFiles = 1;
            var u = NewUploader(server, config);
            string dir = Path.Combine(_root, "s_early");
            Directory.CreateDirectory(dir);
            string id = u.Sync(dir, Facts());
            File.WriteAllText(Path.Combine(dir, "session.json"), "{\"half\":");
            RunFor(u, 150);
            Assert.AreEqual(0, server.Requests.Count);
            Assert.AreEqual(0, u.Pending);
            File.WriteAllText(Path.Combine(dir, "session.json"), SessionDirs.SessionJson);
            RunUntil(u, () => { Interlocked.Add(ref _clockOffset, 1000); return Same(server, id, dir); });
        }

        /// <summary>Going to the background: no frame runs any more, the last lines are sent all the same.</summary>
        [Test]
        public void Live_InTheBackground_SyncSends_WholeUploadsWait()
        {
            var server = new FakeSessionServer();
            string dir = SessionDirs.Make(_root, "s_pause", 0);
            var u = NewUploader(server);
            string id = u.Sync(dir, Facts());
            RunUntil(u, () => Same(server, id, dir));

            Append(dir, "encounter.jsonl", "{\"a\":1}\n");
            u.Sync(dir, Facts()); // the game's OnApplicationPause ran before ours
            u.OnPause(true);
            u.FlushLive(5000);
            Assert.IsTrue(Same(server, id, dir));

            Append(dir, "encounter.jsonl", "{\"a\":2}\n");
            u.Sync(dir, Facts()); // and after ours: Sync itself waits (this is the thread that made the uploader)
            RunFor(u, 0);
            Assert.IsTrue(Same(server, id, dir));

            var watch = System.Diagnostics.Stopwatch.StartNew();
            u.FlushLive(5000);
            Assert.Less(watch.ElapsedMilliseconds, 1000, "nothing to send: no wait");
            string whole = u.Enqueue(SessionDirs.Make(_root, "s_whole", 0), Facts());
            RunFor(u, 200);
            Assert.AreEqual(SessionUploadState.Queued, Info(u, whole).State);
            u.OnPause(false);
            RunUntil(u, () => Is(u, whole, SessionUploadState.Done));
        }

        private string State(string id)
        {
            try
            {
                return File.ReadAllText(Path.Combine(Queue, id + ".state"));
            }
            catch (IOException)
            {
                return ""; // being replaced by the worker
            }
        }

        /// <summary>Upload during a backoff, or just before the app quits: the next launch completes it, also without the directory.</summary>
        [Test, Repeat(5)]
        public void Live_UploadThenQuit_IsCompletedByTheNextLaunch()
        {
            foreach (bool offline in new[] { true, false })
            {
                var server = new FakeSessionServer();
                string dir = SessionDirs.Make(_root, "s_quit" + offline, 0);
                var u = NewUploader(server);
                string id = u.Sync(dir, Facts());
                RunUntil(u, () => Same(server, id, dir));
                if (offline)
                {
                    server.Override(j => j.Url.Contains("/segments/1"), FakeSessionServer.Answer(503, "{}", "3600"));
                    Append(dir, "encounter.jsonl", "{\"a\":1}\n");
                    u.Sync(dir, Facts());
                    RunUntil(u, () => Count(server, "/segments/1") == 1);
                }
                var want = SessionDirs.Files(dir);
                Assert.AreEqual(id, u.Enqueue(dir, Facts()));
                if (offline)
                {
                    RunUntil(u, () => State(id).Contains("copied=1")); // although it is backing off
                    Directory.Delete(dir, true);
                }
                u.Shutdown(5000);
                StringAssert.Contains("closing=1", State(id));
                Interlocked.Add(ref _clockOffset, 3700000);
                var next = NewUploader(server);
                RunUntil(next, () => Is(next, id, SessionUploadState.Done));
                Assert.IsTrue(server.Finished.Contains(id));
                CollectionAssert.AreEquivalent(want.Keys, server.LiveFiles[id].Keys);
                foreach (var kv in want)
                    CollectionAssert.AreEqual(kv.Value, server.LiveFiles[id][kv.Key], kv.Key);
                next.Shutdown(5000);
            }
        }

        /// <summary>The game deletes its directory before the Wi-Fi is back.</summary>
        [Test, Repeat(5)]
        public void Live_AfterUpload_TheDirectoryMayGo()
        {
            var server = new FakeSessionServer();
            string dir = SessionDirs.Make(_root, "s_deleted", 100 * 1024);
            string refused = SessionDirs.Make(_root, "s_deleted2", 100 * 1024);
            var u = NewUploader(server);
            string id = u.Sync(dir, Facts());
            string id2 = u.Sync(refused, Facts());
            RunUntil(u, () => Same(server, id, dir) && Same(server, id2, refused));
            _reach = NetworkReachability.ReachableViaCarrierDataNetwork;
            Append(dir, "encounter.jsonl", "{\"a\":1}\n");
            var want = SessionDirs.Files(dir);
            var want2 = SessionDirs.Files(refused);
            u.Enqueue(dir, Facts());
            u.Enqueue(refused, Facts());
            RunUntil(u, () => State(id).Contains("copied=1") && State(id2).Contains("copied=1"));
            Directory.Delete(dir, true);
            Directory.Delete(refused, true);
            u.Shutdown(5000);

            server.Override(j => j.Url.EndsWith(id2 + "/finish"), FakeSessionServer.Answer(422, "{\"error\":\"bad\",\"reject_code\":\"invalid_archive\"}"));
            _reach = NetworkReachability.ReachableViaLocalAreaNetwork;
            var next = NewUploader(server);
            RunUntil(next, () => Is(next, id, SessionUploadState.Done) && next.Pending == 0 && server.Complete.Count == 1);
            CollectionAssert.AreEquivalent(want.Keys, server.LiveFiles[id].Keys);
            foreach (var kv in want)
                CollectionAssert.AreEqual(kv.Value, server.LiveFiles[id][kv.Key], kv.Key);
            var whole = SessionDirs.Unzip(server.Complete.Single().Value);
            foreach (var kv in want2)
                CollectionAssert.AreEqual(kv.Value, whole[kv.Key], kv.Key);
            Assert.IsEmpty(Directory.GetDirectories(Queue), "the copies are gone");
        }

        /// <summary>The phone left the Wi-Fi while the recording was idle: nothing goes over mobile data.</summary>
        [Test]
        public void Live_WifiLostWhileIdle_NothingIsSent()
        {
            var server = new FakeSessionServer();
            string dir = SessionDirs.Make(_root, "s_left", 0);
            var u = NewUploader(server);
            string id = u.Sync(dir, Facts());
            RunUntil(u, () => Same(server, id, dir));
            RunFor(u, 100);
            int requests = server.Requests.Count;
            _reach = NetworkReachability.ReachableViaCarrierDataNetwork;
            Append(dir, "encounter.jsonl", "{\"a\":1}\n");
            u.Sync(dir, Facts());
            RunFor(u, 200);
            Append(dir, "encounter.jsonl", "{\"a\":2}\n");
            u.OnPause(true);
            u.Sync(dir, Facts());
            u.FlushLive(300);
            u.OnPause(false);
            Assert.AreEqual(requests, server.Requests.Count);
            // Back on Wi-Fi: at once, not after the wait of 30 s.
            _reach = NetworkReachability.ReachableViaLocalAreaNetwork;
            u.Sync(dir, Facts());
            RunUntil(u, () => Same(server, id, dir), 5000);

            // Sync from another thread after a long idle time: the worker asks for a new value first.
            RunFor(u, 100);
            requests = server.Requests.Count;
            Thread.Sleep(3200);
            _reach = NetworkReachability.ReachableViaCarrierDataNetwork;
            Append(dir, "encounter.jsonl", "{\"a\":3}\n");
            var other = new Thread(() => u.Sync(dir, Facts()));
            other.Start();
            other.Join();
            RunFor(u, 300);
            Assert.AreEqual(requests, server.Requests.Count);
        }

        /// <summary>Upload while a segment is on its way that the server refuses: it is uploaded whole.</summary>
        [Test, Repeat(5)]
        public void Live_UploadDuringARefusal_IsNotLost()
        {
            var server = new FakeSessionServer();
            string dir = SessionDirs.Make(_root, "s_race", 0);
            var u = NewUploader(server);
            string id = u.Sync(dir, Facts());
            RunUntil(u, () => Same(server, id, dir));
            string closed = null;
            server.Override(j => j.Url.Contains("/segments/1"), j =>
            {
                closed = u.Enqueue(dir, Facts());
                FakeSessionServer.Answer(413, "{\"error\":\"big\",\"reject_code\":\"too_large\"}")(j);
            });
            Append(dir, "encounter.jsonl", "{\"a\":1}\n");
            u.Sync(dir, Facts());
            RunUntil(u, () => { lock (server.Lock) return server.Complete.Count == 1; });
            Assert.AreEqual(id, closed);
            CollectionAssert.AreEquivalent(SessionDirs.Files(dir).Keys, SessionDirs.Unzip(server.Complete.Single().Value).Keys);
        }

        /// <summary>A segment file damaged on disk is built again, not sent for ever.</summary>
        [Test]
        public void Live_DamagedSegment_IsBuiltAgain()
        {
            var server = new FakeSessionServer();
            string dir = SessionDirs.Make(_root, "s_damaged", 0);
            var u = NewUploader(server);
            string id = u.Sync(dir, Facts());
            RunUntil(u, () => Same(server, id, dir));
            server.Override(j => j.Url.Contains("/segments/1"), FakeSessionServer.Offline);
            Append(dir, "encounter.jsonl", "{\"a\":1}\n");
            u.Sync(dir, Facts());
            RunUntil(u, () => Count(server, "/segments/1") == 1);
            u.Shutdown(5000);
            string segment = Path.Combine(Queue, id + ".seg");
            File.WriteAllBytes(segment, new byte[new FileInfo(segment).Length]);
            server.Override(j => j.Url.Contains("/segments/1"), FakeSessionServer.Answer(400, "{\"error\":\"SHA-256 mismatch\"}"));
            var next = NewUploader(server);
            RunUntil(next, () => { Interlocked.Add(ref _clockOffset, 1000); return Same(server, id, dir); });
        }

        [Test]
        public void Live_SyncBeforeTheDirectoryExists_Waits()
        {
            var server = new FakeSessionServer();
            var u = NewUploader(server);
            string id = u.Sync(Path.Combine(_root, "s_notyet"), Facts());
            RunFor(u, 150);
            string dir = SessionDirs.Make(_root, "s_notyet", 0);
            Assert.AreEqual(id, u.Sync(dir, Facts()));
            RunUntil(u, () => { Interlocked.Add(ref _clockOffset, 1000); return Same(server, id, dir); });
        }

        /// <summary>
        /// The server's fixture (server/internal/sessionfiles/testdata/sdk_live_apm28):
        /// the segments of a recording and the same directory zipped whole.
        /// Written only when OZX_APM28_FIXTURE names the output directory.
        /// </summary>
        [Test]
        public void WriteLiveServerFixture()
        {
            string output = Environment.GetEnvironmentVariable("OZX_APM28_FIXTURE");
            if (string.IsNullOrEmpty(output))
                Assert.Ignore("OZX_APM28_FIXTURE not set");
            var server = new FakeSessionServer();
            string dir = SessionDirs.Make(_root, "2026-12-22_153042", 80 * 1024, 7);
            var u = NewUploader(server);
            string id = u.Sync(dir, Facts());
            RunUntil(u, () => Same(server, id, dir));
            Append(dir, "encounter.jsonl", "{\"t\":50.0,\"ev\":\"room_ready\"}\n");
            Append(dir, "room01_f0_room_1_0/café_1-wave1_event.jsonl", "{\"ev\":\"spawn\"}\n");
            File.WriteAllText(Path.Combine(dir, "empty.jsonl"), "");
            File.SetLastWriteTimeUtc(Path.Combine(dir, "encounter.jsonl"), new DateTime(2026, 12, 22, 15, 31, 0, DateTimeKind.Utc));
            u.Enqueue(dir, Facts());
            RunUntil(u, () => Is(u, id, SessionUploadState.Done));
            Directory.CreateDirectory(output);
            for (int i = 0; i < server.Segments[id].Count; i++)
                File.WriteAllBytes(Path.Combine(output, $"segment{i}.zip"), server.Segments[id][i]);
            OzxApm.Utils.SessionArchive.Create(OzxApm.Utils.SessionArchive.Snapshot(dir), Path.Combine(output, "whole.zip"), new byte[64 * 1024], null);
        }

        [Test]
        public void Live_Record_RoundTrips()
        {
            var r = new SessionFileRecord { Id = "a", Live = true, Closing = true, Segments = 7, PendingSha = "ff", PendingSize = 12, State = SessionUploadState.Recording };
            r.Sent["s/session.json"] = 10;
            r.Sent["s/a b\\c.jsonl"] = 0;
            r.Pending["s/x.jsonl"] = 1L << 33;
            var back = SessionFileRecord.Parse(r.Serialize());
            Assert.AreEqual(r.Serialize(), back.Serialize());
            Assert.AreEqual(0, back.Sent["s/a b\\c.jsonl"]);
            Assert.AreEqual(1L << 33, back.Pending["s/x.jsonl"]);
            Assert.AreEqual(SessionUploadState.Recording, back.State);
            Assert.IsFalse(SessionFileRecord.Parse("id=a\nstate=Queued\n").Live);
        }
    }
}
