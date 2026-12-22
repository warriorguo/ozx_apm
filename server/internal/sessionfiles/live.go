package sessionfiles

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/warriorguo/ozx_apm/server/internal/models"
	"github.com/warriorguo/ozx_apm/server/internal/objstore"
)

// Live recordings (APM-28): a session directory sent while it is still being
// recorded, so that a game killed in the middle and never started again
// leaves what it had sent. One recording is one upload (one index row).
//
//  1. POST /v1/session-files/live             create (or resume): the metadata of
//     a create request without size, checksum and parts. Status "recording".
//  2. PUT  /v1/session-files/{id}/segments/{n}  what was written since segment
//     n-1: a zip whose entries are named "<offset>/<recording>/<path>" and hold
//     the file's bytes from <offset>. Offset 0 replaces the file, any other
//     continues it. Segments are numbered from 0 without gaps.
//  3. POST /v1/session-files/{id}/finish      the directory is complete: the
//     names, sizes and SHA-256 of all its files. The server joins the
//     segments, checks every file, stores the same archive a whole upload
//     would have stored and marks the upload "complete".
//
// The index row is the authority: part_count is the number of segments
// accepted, sha256 the last one's (so a repeated segment is recognised),
// size_bytes and raw_bytes their totals. A segment object is written before
// the row that counts it. Whenever client and server disagree the server
// answers 409 with next_segment, and the client sends every file again from
// offset 0 from there: no other recovery is needed.
//
// While "recording" a download joins the segments on request. Whether such a
// recording is still going on or was cut short cannot be known; updated_at is
// the last time the device sent something.
//
// Storage: <prefix>live/<upload>/<n>, deleted at finish or with the recording,
// and <prefix>live/<upload>/open, written before the row: only a deletion
// (privacy, expiry) removes it while a request may still run, so a request
// that wrote a row and finds it missing knows that it must take the row back.
// Finish leaves it (the daily sweep removes it): a late request of another
// replica must not take a complete recording for a deleted one.

// Limits of live recordings.
const (
	// MaxLiveRawBytes bounds the uncompressed bytes of all the segments: a
	// recording is joined in memory (OZX's are about 1 MB, 1.5 MB at most).
	MaxLiveRawBytes = 32 << 20
	MaxSegments     = 5000
	MaxLiveFiles    = 10000
	// MaxFinishBody holds the manifest of MaxLiveFiles files.
	MaxFinishBody = 4 << 20
)

// LiveState is the answer to the live requests.
type LiveState struct {
	UploadID    string `json:"upload_id"`
	Status      string `json:"status"`
	NextSegment int    `json:"next_segment"`
	FileCount   uint32 `json:"file_count,omitempty"`
}

func liveState(f models.SessionFile) *LiveState {
	st := &LiveState{UploadID: f.UploadID, Status: f.Status, NextSegment: int(f.PartCount)}
	if f.Status == models.SessionFileComplete {
		st.FileCount = f.FileCount
	}
	return st
}

// LivePrefix is the prefix of a live recording's segment objects.
func (s *Service) LivePrefix(uploadID string) string { return s.cfg.Prefix + "live/" + uploadID + "/" }

func (s *Service) markerKey(uploadID string) string { return s.LivePrefix(uploadID) + "open" }

func (s *Service) segmentKey(uploadID string, n int) string {
	return fmt.Sprintf("%s%06d", s.LivePrefix(uploadID), n)
}

// lockLive serializes the requests of one recording in this process (a
// client's repeated request while its first is still running).
func (s *Service) lockLive(ctx context.Context, uploadID string) (func(), bool) {
	for {
		s.mu.Lock()
		held, busy := s.live[uploadID]
		if !busy {
			done := make(chan struct{})
			s.live[uploadID] = done
			s.mu.Unlock()
			return func() {
				s.mu.Lock()
				delete(s.live, uploadID)
				s.mu.Unlock()
				close(done)
			}, true
		}
		s.mu.Unlock()
		select {
		case <-held:
		case <-ctx.Done():
			return nil, false
		}
	}
}

func liveVersion(segments uint32) uint64 {
	// Ordered by the number of segments, not by the clock of the replica
	// that wrote the row; any later state's rank is higher.
	return models.SessionFileStatusRank(models.SessionFileRecording)<<48 | uint64(segments)
}

func outOfStep(next uint32) *Error {
	n := int(next)
	return &Error{Status: http.StatusConflict, NextSegment: &n,
		Message: fmt.Sprintf("the server has %d segments: send every file again from offset 0, as segment %d", next, next)}
}

// CreateLive starts a live recording or tells how far it is.
func (s *Service) CreateLive(ctx context.Context, req CreateRequest) (*LiveState, error) {
	// The size, the checksum and the parts are not known yet: values that
	// pass the shared checks, cleared below.
	req.SizeBytes, req.SHA256 = MinArchiveBytes, strings.Repeat("0", 64)
	req.PartBytes, req.PartCount, req.FileCount, req.RawBytes = MinPartBytes, 0, 0, 0
	now := s.now()
	f, verr := s.validateCreate(req, now)
	if verr != nil {
		return nil, verr
	}
	f.Status = models.SessionFileRecording
	f.Version = liveVersion(0)
	f.SizeBytes, f.PartBytes, f.PartCount, f.SHA256 = 0, 0, 0, ""

	unlock, ok := s.lockLive(ctx, f.UploadID)
	if !ok {
		return nil, retryLater(http.StatusServiceUnavailable, 5, "busy, retry")
	}
	defer unlock()
	existing, err := s.store.GetSessionFile(ctx, f.UploadID)
	if err != nil {
		s.logger.Error("session files: read upload", zap.String("upload_id", f.UploadID), zap.Error(err))
		return nil, storageError(err)
	}
	if existing != nil {
		if existing.DeviceID != f.DeviceID || existing.RecordingName != f.RecordingName || existing.PartBytes != 0 {
			return nil, reject(http.StatusConflict, "upload_conflict", "upload %s exists with another device or recording", f.UploadID)
		}
		return liveState(*existing), nil
	}
	uploads, bytes, _, err := s.store.SessionFileDeviceUsage(ctx, f.DeviceID, now.Add(-24*time.Hour))
	if err != nil {
		s.logger.Error("session files: device usage", zap.Error(err))
		return nil, storageError(err)
	}
	if int(uploads) >= s.cfg.MaxUploadsPerDay || int64(bytes) >= s.cfg.MaxBytesPerDay {
		return nil, retryLater(http.StatusTooManyRequests, 3600, "this device uploaded %d recordings (%d bytes) in 24 hours; retry later", uploads, bytes)
	}
	if err := s.obj.PutObject(ctx, s.markerKey(f.UploadID), []byte(f.UploadID), "text/plain"); err != nil {
		s.logger.Error("session files: store the live marker", zap.String("upload_id", f.UploadID), zap.Error(err))
		return nil, retryLater(http.StatusServiceUnavailable, 10, "object store error, retry")
	}
	if err := s.store.InsertSessionFile(ctx, f); err != nil {
		s.logger.Error("session files: insert upload", zap.String("upload_id", f.UploadID), zap.Error(err))
		return nil, storageError(err)
	}
	s.logger.Info("session files: live recording started", zap.String("upload_id", f.UploadID),
		zap.String("build_type", f.BuildType), zap.String("git_commit", f.GitCommit))
	return liveState(f), nil
}

// liveUpload reads the recording's row (never cached) and checks its owner.
func (s *Service) liveUpload(ctx context.Context, uploadID, deviceID string) (*models.SessionFile, error) {
	if !ValidUploadID(uploadID) {
		return nil, badRequest("invalid upload id")
	}
	f, err := s.store.GetSessionFile(ctx, uploadID)
	if err != nil {
		s.logger.Error("session files: read upload", zap.String("upload_id", uploadID), zap.Error(err))
		return nil, storageError(err)
	}
	if e := checkOwner(f, deviceID); e != nil {
		return nil, e
	}
	if f.Status != models.SessionFileRecording && f.Status != models.SessionFileComplete {
		return nil, reject(http.StatusConflict, "upload_conflict", "upload %s is not a live recording", uploadID)
	}
	return f, nil
}

// PutSegment stores segment n of a live recording.
func (s *Service) PutSegment(ctx context.Context, uploadID string, n int, deviceID, sha string, body io.Reader) (*LiveState, error) {
	if !hex64Re.MatchString(sha) {
		return nil, badRequest("X-Apm-Part-Sha256 must be the segment's SHA-256 (64 lower-case hex digits)")
	}
	// The body first, without the recording's lock: a connection that died
	// half-way must not hold up the retry until its read times out.
	if !s.acquire(ctx, s.partSlots) {
		return nil, retryLater(http.StatusServiceUnavailable, 5, "busy, retry")
	}
	defer func() { <-s.partSlots }()
	data, err := io.ReadAll(io.LimitReader(body, MaxPartBytes+1))
	if err != nil {
		return nil, retryLater(http.StatusBadRequest, 1, "reading the segment failed: %v", err)
	}
	if len(data) > MaxPartBytes {
		return nil, badRequest("segment %d is larger than %d bytes", n, MaxPartBytes)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != sha {
		return nil, &Error{Status: http.StatusBadRequest, Message: fmt.Sprintf("segment %d: SHA-256 mismatch, send it again", n), RetryAfter: 1}
	}
	unlock, ok := s.lockLive(ctx, uploadID)
	if !ok {
		return nil, retryLater(http.StatusServiceUnavailable, 5, "busy, retry")
	}
	defer unlock()
	f, err := s.liveUpload(ctx, uploadID, deviceID)
	if err != nil {
		return nil, err
	}
	if f.Status == models.SessionFileComplete {
		return liveState(*f), nil // finished already: not needed any more
	}
	next := int(f.PartCount)
	if n == next-1 && sha == f.SHA256 {
		return liveState(*f), nil // its answer was lost
	}
	if n != next {
		return nil, outOfStep(f.PartCount)
	}
	if next >= MaxSegments {
		return nil, reject(http.StatusRequestEntityTooLarge, "too_large", "more than %d segments", MaxSegments)
	}
	entries, raw, err := readSegment(data, f.RecordingName, MaxLiveRawBytes-int64(f.RawBytes), nil)
	if errors.Is(err, errTooLarge) {
		return nil, reject(http.StatusRequestEntityTooLarge, "too_large", "a live recording may hold %d bytes; upload it whole when it is complete", MaxLiveRawBytes)
	}
	if err != nil {
		return nil, reject(http.StatusUnprocessableEntity, "invalid_archive", "segment %d: %v", n, err)
	}
	if n == 0 && !entries[f.RecordingName+"/session.json"] {
		return nil, reject(http.StatusUnprocessableEntity, "invalid_archive", "segment 0 must hold session.json")
	}
	if err := s.obj.PutObject(ctx, s.segmentKey(uploadID, n), data, "application/zip"); err != nil {
		s.logger.Error("session files: store segment", zap.String("upload_id", uploadID), zap.Int("segment", n), zap.Error(err))
		return nil, retryLater(http.StatusServiceUnavailable, 10, "object store error, retry")
	}
	row := *f
	row.PartCount = uint32(n + 1)
	row.Version = liveVersion(row.PartCount)
	row.UpdatedAt = s.now().UTC()
	row.SHA256 = sha
	row.SizeBytes += uint64(len(data))
	row.RawBytes += uint64(raw)
	if err := s.store.InsertSessionFile(ctx, row); err != nil {
		s.logger.Error("session files: insert segment", zap.String("upload_id", uploadID), zap.Error(err))
		return nil, storageError(err)
	}
	// As in runCommit: a deletion (privacy, expiry) that ran meanwhile removed
	// the objects; the row just written must not outlive them.
	if gone := s.liveDeleted(ctx, uploadID); gone != nil {
		return nil, gone
	}
	return liveState(row), nil
}

// liveDeleted removes what a request wrote for a recording that was deleted
// while the request ran (its marker is gone); nil when it was not.
func (s *Service) liveDeleted(ctx context.Context, uploadID string) error {
	if _, err := s.obj.HeadObject(ctx, s.markerKey(uploadID)); !objstore.IsNotFound(err) {
		return nil
	}
	s.logger.Warn("session files: the live recording was deleted while it was written", zap.String("upload_id", uploadID))
	if err := s.store.DeleteSessionFileRows(ctx, []string{uploadID}); err != nil {
		s.logger.Error("session files: delete the row of a deleted upload", zap.String("upload_id", uploadID), zap.Error(err))
	}
	s.deletePrefix(ctx, s.LivePrefix(uploadID))
	return &Error{Status: http.StatusNotFound, Message: "the recording was deleted while it was written"}
}

// FinishFile is one file of the complete directory.
type FinishFile struct {
	Path   string `json:"path"` // "<recording>/<relative path>"
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// FinishRequest is the body of POST /v1/session-files/{id}/finish.
type FinishRequest struct {
	DeviceID string       `json:"device_id"`
	Files    []FinishFile `json:"files"`
}

// Finish joins the segments, checks every file against the device's and
// completes the recording. Files the device does not name (deleted since)
// are left out. Files that differ: 409 with resend, their paths.
func (s *Service) Finish(ctx context.Context, uploadID string, req FinishRequest) (*LiveState, error) {
	unlock, ok := s.lockLive(ctx, uploadID)
	if !ok {
		return nil, retryLater(http.StatusServiceUnavailable, 5, "busy, retry")
	}
	defer unlock()
	f, err := s.liveUpload(ctx, uploadID, req.DeviceID)
	if err != nil {
		return nil, err
	}
	if f.Status == models.SessionFileComplete {
		return liveState(*f), nil
	}
	if len(req.Files) == 0 || len(req.Files) > MaxLiveFiles {
		return nil, badRequest("files: 1-%d files", MaxLiveFiles)
	}
	want := make(map[string]FinishFile, len(req.Files))
	for _, w := range req.Files {
		if _, dup := want[w.Path]; dup || w.Size < 0 || !hex64Re.MatchString(w.SHA256) {
			return nil, badRequest("files: %q twice, or without a size and SHA-256", clean(w.Path, 200))
		}
		want[w.Path] = w
	}
	if !s.acquire(ctx, s.commitSlots) {
		return nil, retryLater(http.StatusServiceUnavailable, 10, "busy, retry")
	}
	defer func() { <-s.commitSlots }()
	joined, err := s.join(ctx, *f)
	if err != nil {
		s.logger.Error("session files: join segments", zap.String("upload_id", uploadID), zap.Error(err))
		return nil, retryLater(http.StatusServiceUnavailable, 10, "object store error, retry")
	}
	var resend []string
	for p, w := range want {
		got := joined[p]
		if got == nil || int64(len(got.data)) != w.Size {
			resend = append(resend, p)
			continue
		}
		if sum := sha256.Sum256(got.data); hex.EncodeToString(sum[:]) != w.SHA256 {
			resend = append(resend, p)
		}
	}
	if len(resend) > 0 {
		sort.Strings(resend)
		return nil, &Error{Status: http.StatusConflict, Resend: resend, Message: fmt.Sprintf("%d files differ: send them again from offset 0", len(resend))}
	}
	for p := range joined {
		if _, ok := want[p]; !ok {
			delete(joined, p)
		}
	}
	archive, err := joined.archive()
	if err != nil {
		return nil, err
	}
	files, raw, verr := ValidateArchive(bytes.NewReader(archive), int64(len(archive)), f.RecordingName)
	if verr != nil {
		return nil, reject(http.StatusUnprocessableEntity, "invalid_archive", "invalid recording: %v", verr)
	}
	if err := s.obj.PutObject(ctx, f.ObjectKey, archive, "application/zip"); err != nil {
		s.logger.Error("session files: store the joined recording", zap.String("upload_id", uploadID), zap.Error(err))
		return nil, retryLater(http.StatusServiceUnavailable, 10, "object store error, retry")
	}
	sum := sha256.Sum256(archive)
	done := *f
	now := s.now().UTC()
	done.Status = models.SessionFileComplete
	done.Version = models.SessionFileVersion(done.Status, now)
	done.UpdatedAt = now
	done.SizeBytes, done.SHA256 = uint64(len(archive)), hex.EncodeToString(sum[:])
	done.FileCount, done.RawBytes = uint32(files), raw
	if err := s.store.InsertSessionFile(ctx, done); err != nil {
		s.logger.Error("session files: insert completion", zap.String("upload_id", uploadID), zap.Error(err))
		return nil, storageError(err)
	}
	if gone := s.liveDeleted(ctx, uploadID); gone != nil {
		if err := s.obj.DeleteObject(ctx, f.ObjectKey); err != nil {
			s.logger.Error("session files: delete the archive of a deleted upload", zap.String("upload_id", uploadID), zap.Error(err))
		}
		return nil, gone
	}
	for n := 0; n < int(f.PartCount); n++ { // not the marker; what is left goes with the daily sweep
		if err := s.obj.DeleteObject(ctx, s.segmentKey(uploadID, n)); err != nil {
			s.logger.Warn("session files: delete segment", zap.String("upload_id", uploadID), zap.Int("segment", n), zap.Error(err))
			break
		}
	}
	s.logger.Info("session files: live recording complete", zap.String("upload_id", uploadID), zap.String("git_commit", f.GitCommit),
		zap.Uint32("segments", f.PartCount), zap.Int("size_bytes", len(archive)), zap.Int("files", files), zap.Uint64("raw_bytes", raw))
	return liveState(done), nil
}

// ------------------------------------------------------------------
// Joining

type liveFile struct {
	data       []byte
	time, date uint16 // MS-DOS, as the device wrote them
}

type liveFiles map[string]*liveFile

// join applies the segments the row counts, in order.
func (s *Service) join(ctx context.Context, f models.SessionFile) (liveFiles, error) {
	files := liveFiles{}
	left := int64(MaxLiveRawBytes)
	for n := 0; n < int(f.PartCount); n++ {
		rc, _, err := s.obj.GetObject(ctx, s.segmentKey(f.UploadID, n))
		if err != nil {
			return nil, fmt.Errorf("segment %d: %w", n, err)
		}
		data, err := io.ReadAll(io.LimitReader(rc, MaxPartBytes+1))
		rc.Close()
		if err != nil {
			return nil, fmt.Errorf("segment %d: %w", n, err)
		}
		_, raw, err := readSegment(data, f.RecordingName, left, files)
		if err != nil {
			return nil, fmt.Errorf("segment %d: %w", n, err)
		}
		left -= raw
	}
	return files, nil
}

var errTooLarge = errors.New("too many bytes")

// readSegment checks a segment completely (names, checksums, at most limit
// uncompressed bytes), returns the paths it writes from offset 0 (true) or
// continues (false) and its uncompressed bytes, and applies it to files
// (nil: only check).
func readSegment(data []byte, recording string, limit int64, files liveFiles) (map[string]bool, int64, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, 0, fmt.Errorf("not a zip archive: %v", err)
	}
	if len(zr.File) == 0 || len(zr.File) > MaxLiveFiles {
		return nil, 0, fmt.Errorf("%d entries; 1-%d expected", len(zr.File), MaxLiveFiles)
	}
	paths := make(map[string]bool, len(zr.File))
	var raw int64
	for _, e := range zr.File {
		at, name, _ := strings.Cut(e.Name, "/")
		offset, err := strconv.ParseInt(at, 10, 64)
		if err != nil || offset < 0 || strconv.FormatInt(offset, 10) != at {
			return nil, 0, fmt.Errorf("entry %q does not start with an offset", e.Name)
		}
		if err := checkEntryName(name, recording+"/"); err != nil {
			return nil, 0, err
		}
		if strings.HasSuffix(name, "/") || !e.Mode().IsRegular() || (e.Method != zip.Store && e.Method != zip.Deflate) {
			return nil, 0, fmt.Errorf("entry %q is not a plain file", e.Name)
		}
		if _, dup := paths[name]; dup {
			return nil, 0, fmt.Errorf("entry %q appears twice", name)
		}
		paths[name] = offset == 0
		var buf bytes.Buffer
		if e.UncompressedSize64 > 0 || e.CompressedSize64 > 0 { // Mono deflates an empty file to nothing
			rc, err := e.Open()
			if err != nil {
				return nil, 0, fmt.Errorf("entry %q: %v", e.Name, err)
			}
			n, err := io.Copy(&buf, io.LimitReader(rc, limit-raw+1)) // the zip reader checks the CRC at the end
			rc.Close()
			if err != nil {
				return nil, 0, fmt.Errorf("entry %q: %v", e.Name, err)
			}
			if raw += n; raw > limit {
				return nil, 0, errTooLarge
			}
		}
		if files == nil {
			continue
		}
		cur := files[name]
		if offset == 0 {
			cur = &liveFile{}
			files[name] = cur
		}
		if cur == nil || offset > int64(len(cur.data)) {
			continue // a gap: keep what is certain; Finish asks for the file again
		}
		cur.data = append(cur.data[:offset], buf.Bytes()...)
		cur.time, cur.date = e.ModifiedTime, e.ModifiedDate //nolint:staticcheck // kept as written
	}
	return paths, raw, nil
}

// archive zips the files as the SDK zips a whole directory: sorted names,
// the device's file times.
func (files liveFiles) archive() ([]byte, error) {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range names {
		f := files[name]
		h := &zip.FileHeader{Name: name, Method: zip.Deflate}
		h.ModifiedTime, h.ModifiedDate = f.time, f.date //nolint:staticcheck // Modified would convert the zone
		w, err := zw.CreateHeader(h)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ErrNothingRecorded: a live recording whose first segment has not arrived.
var ErrNothingRecorded = errors.New("nothing of the recording has arrived yet")

// openLive joins a recording in progress (or cut short) for a download.
func (s *Service) openLive(ctx context.Context, f models.SessionFile) (*Download, error) {
	if f.PartCount == 0 {
		return nil, ErrNothingRecorded
	}
	if !s.acquire(ctx, s.commitSlots) {
		return nil, errors.New("busy")
	}
	defer func() { <-s.commitSlots }()
	files, err := s.join(ctx, f)
	if err != nil {
		return nil, err
	}
	archive, err := files.archive()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(archive)
	return &Download{Body: io.NopCloser(bytes.NewReader(archive)), Size: int64(len(archive)),
		SHA256: hex.EncodeToString(sum[:]), Status: f.Status}, nil
}

// checkEntryName: the name is a clean relative path under root.
func checkEntryName(name, root string) error {
	if strings.ContainsAny(name, "\\\x00:") || len(name) > 512 || strings.ToValidUTF8(name, "") != name {
		return fmt.Errorf("entry %q: invalid name", name)
	}
	if !strings.HasPrefix(name, root) {
		return fmt.Errorf("entry %q is outside %s", name, root)
	}
	clean := path.Clean(name)
	if strings.HasSuffix(name, "/") {
		clean += "/"
	}
	if clean != name || strings.Contains(name, "//") {
		return fmt.Errorf("entry %q is not a clean relative path", name)
	}
	for _, seg := range strings.Split(strings.TrimSuffix(name, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("entry %q has an empty, . or .. segment", name)
		}
	}
	return nil
}
