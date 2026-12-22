package sessionfiles

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/warriorguo/ozx_apm/server/internal/models"
)

// liveDevice plays the SDK: a directory that grows, sent as segments.
type liveDevice struct {
	e     *env
	id    string
	files map[string]string // path below the recording -> content
	sent  map[string]int
	n     int
}

func newLiveDevice(t *testing.T, e *env) *liveDevice {
	t.Helper()
	d := &liveDevice{e: e, id: newUploadID(t), sent: map[string]int{}, files: map[string]string{
		"session.json": testSessionJSON, "playermovement.jsonl": "{\"t\":1}\n"}}
	st, err := e.svc.CreateLive(context.Background(), d.create())
	if err != nil || st.Status != models.SessionFileRecording || st.NextSegment != 0 {
		t.Fatalf("create live: %+v %v", st, err)
	}
	return d
}

func (d *liveDevice) create() CreateRequest {
	r := createReq(d.id, nil, 0)
	r.SHA256, r.SizeBytes = "", 0
	return r
}

func (d *liveDevice) segment(t *testing.T) []byte {
	t.Helper()
	var entries []zipEntry
	for _, p := range sortedKeys(d.files) {
		at, known := d.sent[p]
		if c := d.files[p]; !known || at < len(c) {
			entries = append(entries, zipEntry{name: strconv.Itoa(at) + "/" + testRecording + "/" + p, data: []byte(c[at:])})
		}
	}
	return makeZip(t, entries)
}

func sortedKeys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (d *liveDevice) acked() {
	for p, c := range d.files {
		d.sent[p] = len(c)
	}
	d.n++
}

func (d *liveDevice) put(n int, seg []byte) (*LiveState, error) {
	return d.e.svc.PutSegment(context.Background(), d.id, n, testDevice, shaHex(seg), bytes.NewReader(seg))
}

func (d *liveDevice) sync(t *testing.T) {
	t.Helper()
	st, err := d.put(d.n, d.segment(t))
	if err != nil || st.NextSegment != d.n+1 {
		t.Fatalf("segment %d: %+v %v", d.n, st, err)
	}
	d.acked()
}

func (d *liveDevice) finish() (*LiveState, error) {
	req := FinishRequest{DeviceID: testDevice}
	for p, c := range d.files {
		req.Files = append(req.Files, FinishFile{Path: testRecording + "/" + p, Size: int64(len(c)), SHA256: shaHex([]byte(c))})
	}
	return d.e.svc.Finish(context.Background(), d.id, req)
}

func (d *liveDevice) row(t *testing.T) models.SessionFile {
	t.Helper()
	f, err := d.e.store.GetSessionFile(context.Background(), d.id)
	if err != nil || f == nil {
		t.Fatalf("row: %+v %v", f, err)
	}
	return *f
}

// download returns the archive's files, checked against its metadata.
func (d *liveDevice) download(t *testing.T) map[string]string {
	t.Helper()
	dl, err := d.e.svc.Open(context.Background(), d.row(t))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(dl.Body)
	dl.Body.Close()
	if dl.Size != int64(len(data)) || dl.SHA256 != shaHex(data) {
		t.Fatalf("download: size %d of %d, sha %s", dl.Size, len(data), dl.SHA256)
	}
	if _, _, err := ValidateArchive(bytes.NewReader(data), dl.Size, testRecording); err != nil {
		t.Fatalf("not a session directory: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), dl.Size)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		out[strings.TrimPrefix(f.Name, testRecording+"/")] = string(b)
	}
	return out
}

func sameFiles(t *testing.T, got, want map[string]string) {
	t.Helper()
	if strings.Join(sortedKeys(got), ",") != strings.Join(sortedKeys(want), ",") {
		t.Fatalf("files %v, want %v", sortedKeys(got), sortedKeys(want))
	}
	for p := range want {
		if got[p] != want[p] {
			t.Fatalf("%s is %q, want %q", p, got[p], want[p])
		}
	}
}

func TestLive_SegmentsThenFinish(t *testing.T) {
	e := newEnv(t, Config{})
	d := newLiveDevice(t, e)
	if _, err := e.svc.Open(context.Background(), d.row(t)); err != ErrNothingRecorded {
		t.Fatalf("before the first segment: %v", err)
	}
	d.sync(t)
	// The game goes on; a kill here would leave exactly this.
	sameFiles(t, d.download(t), d.files)
	atSegment1 := map[string]string{}
	for k, v := range d.files {
		atSegment1[k] = v
	}
	d.files["playermovement.jsonl"] += "{\"t\":2}\n"
	d.files["room01_a/worm_event.jsonl"] = "{\"ev\":\"spawn\"}\n"
	d.files["empty.jsonl"] = ""
	sameFiles(t, d.download(t), atSegment1)
	e.now = e.now.Add(time.Minute)
	d.sync(t)
	d.files["room01_a/worm_event.jsonl"] += "{\"ev\":\"died\"}\n"
	d.sync(t)
	sameFiles(t, d.download(t), d.files)
	row := d.row(t)
	if row.Status != models.SessionFileRecording || row.PartCount != 3 || !row.UpdatedAt.Equal(e.now) || row.GitCommit != testCommit {
		t.Fatalf("row %+v", row)
	}

	st, err := d.finish()
	if err != nil || st.Status != models.SessionFileComplete || st.FileCount != 4 {
		t.Fatalf("finish %+v %v", st, err)
	}
	sameFiles(t, d.download(t), d.files)
	row = d.row(t)
	if stored, ok := e.s3.Object(row.ObjectKey); !ok || row.SHA256 != shaHex(stored) || row.SizeBytes != uint64(len(stored)) || row.FileCount != 4 {
		t.Fatalf("complete row %+v", row)
	}
	if keys := e.s3.Keys("session-files/live/"); len(keys) != 1 || keys[0] != e.svc.markerKey(d.id) {
		t.Fatalf("segments left: %v", keys)
	}
	// One record, whatever is repeated afterwards.
	if st, err := d.finish(); err != nil || st.Status != models.SessionFileComplete {
		t.Fatalf("finish again %+v %v", st, err)
	}
	if st, err := e.svc.CreateLive(context.Background(), d.create()); err != nil || st.Status != models.SessionFileComplete {
		t.Fatalf("create again %+v %v", st, err)
	}
	if st, err := d.put(3, d.segmentOf(t, "late.jsonl", 0, "x")); err != nil || st.Status != models.SessionFileComplete {
		t.Fatalf("late segment %+v %v", st, err)
	}
	if l, _ := e.svc.List(context.Background(), models.SessionFileFilter{}); len(l) != 1 {
		t.Fatalf("%d records", len(l))
	}
	if keys := e.s3.Keys("session-files/"); len(keys) != 2 {
		t.Fatalf("objects %v", keys)
	}
	// The daily sweep takes the marker, not the archive.
	for _, k := range e.s3.Keys("session-files/") {
		e.s3.SetModified(k, e.now)
	}
	e.now = e.now.Add(25 * time.Hour)
	if n, err := e.svc.SweepOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("swept %d %v", n, err)
	}
	sameFiles(t, d.download(t), d.files)
}

func (d *liveDevice) segmentOf(t *testing.T, path string, offset int, content string) []byte {
	return makeZip(t, []zipEntry{{name: strconv.Itoa(offset) + "/" + testRecording + "/" + path, data: []byte(content)}})
}

func TestLive_LostAnswerAndOutOfStep(t *testing.T) {
	e := newEnv(t, Config{})
	d := newLiveDevice(t, e)
	seg := d.segment(t)
	for i := 0; i < 2; i++ { // the first answer was lost
		if st, err := d.put(0, seg); err != nil || st.NextSegment != 1 {
			t.Fatalf("%+v %v", st, err)
		}
	}
	if r := d.row(t); r.PartCount != 1 || r.SizeBytes != uint64(len(seg)) {
		t.Fatalf("counted twice: %+v", r)
	}
	// The device lost its state: other content for a number already used, or
	// a number ahead. It learns the next one and sends every file from 0.
	for _, n := range []int{0, 5} {
		_, err := d.put(n, d.segmentOf(t, "session.json", 0, testSessionJSON+" "))
		if x := wantError(t, err, http.StatusConflict, ""); x.NextSegment == nil || *x.NextSegment != 1 {
			t.Fatalf("segment %d: %+v", n, x)
		}
	}
	d.n, d.sent = 1, map[string]int{}
	d.files["playermovement.jsonl"] = "{\"rewritten\":1}\n"
	d.sync(t)
	sameFiles(t, d.download(t), d.files)
	if st, err := e.svc.CreateLive(context.Background(), d.create()); err != nil || st.NextSegment != 2 {
		t.Fatalf("resume %+v %v", st, err)
	}
}

func TestLive_FinishFindsWhatDiffers(t *testing.T) {
	e := newEnv(t, Config{})
	d := newLiveDevice(t, e)
	d.files["gone.jsonl"] = "deleted later\n"
	d.sync(t)
	// A gap (never sent by a correct device) keeps what is certain.
	if _, err := d.put(1, d.segmentOf(t, "playermovement.jsonl", 100, "after a gap")); err != nil {
		t.Fatal(err)
	}
	d.n++
	sameFiles(t, d.download(t), d.files)
	delete(d.files, "gone.jsonl")
	d.files["session.json"] = strings.Replace(testSessionJSON, "Gameplay", "gameplay", 1) // same size
	d.files["new.jsonl"] = "never sent\n"
	x := func() *Error { _, err := d.finish(); return wantError(t, err, http.StatusConflict, "") }()
	if got := strings.Join(x.Resend, ","); got != testRecording+"/new.jsonl,"+testRecording+"/session.json" {
		t.Fatalf("resend %s", got)
	}
	if d.row(t).Status != models.SessionFileRecording {
		t.Fatal("completed although files differ")
	}
	delete(d.sent, "session.json")
	d.sync(t)
	if st, err := d.finish(); err != nil || st.Status != models.SessionFileComplete {
		t.Fatalf("%+v %v", st, err)
	}
	sameFiles(t, d.download(t), d.files)
}

func TestLive_Refusals(t *testing.T) {
	e := newEnv(t, Config{MaxUploadsPerDay: 3})
	ctx := context.Background()
	d := newLiveDevice(t, e)
	release := d.create()
	release.BuildType = "release"
	_, err := e.svc.CreateLive(ctx, release)
	wantError(t, err, http.StatusForbidden, "release_build")
	other := d.create()
	other.DeviceID = "other-device"
	_, err = e.svc.CreateLive(ctx, other)
	wantError(t, err, http.StatusConflict, "upload_conflict")

	good := d.segment(t)
	_, err = e.svc.PutSegment(ctx, d.id, 0, "other-device", shaHex(good), bytes.NewReader(good))
	wantError(t, err, http.StatusForbidden, "wrong_device")
	_, err = e.svc.PutSegment(ctx, newUploadID(t), 0, testDevice, shaHex(good), bytes.NewReader(good))
	wantError(t, err, http.StatusNotFound, "")
	_, err = e.svc.PutSegment(ctx, d.id, 0, testDevice, shaHex([]byte("x")), bytes.NewReader(good))
	wantError(t, err, http.StatusBadRequest, "") // damaged on the way: sent again
	for name, seg := range map[string][]byte{
		"not a zip":        []byte("hello"),
		"no session.json":  d.segmentOf(t, "a.jsonl", 0, "x"),
		"outside":          makeZip(t, []zipEntry{{name: "0/other/session.json", data: []byte("{}")}}),
		"traversal":        makeZip(t, []zipEntry{{name: "0/" + testRecording + "/../x", data: []byte("{}")}}),
		"no offset":        makeZip(t, []zipEntry{{name: testRecording + "/session.json", data: []byte("{}")}}),
		"negative offset":  makeZip(t, []zipEntry{{name: "-1/" + testRecording + "/session.json", data: []byte("{}")}}),
		"directory":        makeZip(t, []zipEntry{{name: "0/" + testRecording + "/room/"}}),
		"same file twice":  makeZip(t, []zipEntry{{name: "0/" + testRecording + "/session.json"}, {name: "1/" + testRecording + "/session.json"}}),
		"continues a file": d.segmentOf(t, "session.json", 7, "x"),
	} {
		_, err := d.put(0, seg)
		if err == nil {
			t.Fatalf("%s: accepted", name)
		}
		wantError(t, err, http.StatusUnprocessableEntity, "invalid_archive")
	}
	if len(e.s3.Keys("session-files/live/")) != 1 { // the marker
		t.Fatal("a refused segment was stored")
	}
	// The uncompressed bytes are bounded over all segments.
	d.sync(t)
	_, err = d.put(1, d.segmentOf(t, "big.jsonl", 0, strings.Repeat("a", MaxLiveRawBytes)))
	wantError(t, err, http.StatusRequestEntityTooLarge, "too_large")

	// The two protocols do not mix on one upload.
	wantError(t, e.svc.PutPart(ctx, d.id, 0, testDevice, shaHex(good), bytes.NewReader(good)), http.StatusConflict, "upload_conflict")
	_, err = e.svc.Commit(ctx, d.id, CommitRequest{DeviceID: testDevice})
	wantError(t, err, http.StatusConflict, "upload_conflict")
	data := sessionZip(t, testRecording)
	whole, _ := e.upload(t, data, MinPartBytes)
	_, err = e.svc.PutSegment(ctx, whole, 0, testDevice, shaHex(good), bytes.NewReader(good))
	if err != nil { // complete: ignored, as a late part is
		t.Fatal(err)
	}
	// Live recordings count for the daily limit but are not "open" uploads.
	newLiveDevice(t, e)
	_, err = e.svc.CreateLive(ctx, func() CreateRequest { r := d.create(); r.UploadID = newUploadID(t); return r }())
	wantError(t, err, http.StatusTooManyRequests, "")
}

func TestLive_StorageFailuresAreRetried(t *testing.T) {
	e := newEnv(t, Config{})
	d := newLiveDevice(t, e)
	seg := d.segment(t)
	e.s3.Fail("put", 3)
	_, err := d.put(0, seg)
	wantError(t, err, http.StatusServiceUnavailable, "")
	d.sync(t)
	e.s3.Fail("get", 3)
	_, err = d.finish()
	wantError(t, err, http.StatusServiceUnavailable, "")
	if st, err := d.finish(); err != nil || st.Status != models.SessionFileComplete {
		t.Fatalf("%+v %v", st, err)
	}
}

// A recording cut short stays as long as a complete one; then its segments go.
func TestLive_ExpirySweepAndPurge(t *testing.T) {
	e := newEnv(t, Config{})
	ctx := context.Background()
	d := newLiveDevice(t, e)
	d.sync(t)
	d.files["playermovement.jsonl"] += "x\n"
	d.sync(t)
	old := e.now
	for _, k := range e.s3.Keys("session-files/live/") {
		e.s3.SetModified(k, old)
	}
	orphan := "session-files/live/" + newUploadID(t) + "/000000"
	e.s3.Put(orphan, []byte("x"))
	e.s3.SetModified(orphan, old)
	e.now = e.now.Add(20 * 24 * time.Hour)
	if n, err := e.svc.ExpireOnce(ctx); err != nil || n != 0 {
		t.Fatalf("after 20 days: %d %v", n, err)
	}
	if n, err := e.svc.SweepOnce(ctx); err != nil || n != 1 {
		t.Fatalf("swept %d %v, want the orphan", n, err)
	}
	sameFiles(t, d.download(t), d.files)
	e.now = e.now.Add(11 * 24 * time.Hour)
	if n, err := e.svc.ExpireOnce(ctx); err != nil || n != 1 {
		t.Fatalf("after 31 days: %d %v", n, err)
	}
	if keys := e.s3.Keys("session-files/"); len(keys) != 0 {
		t.Fatalf("left: %v", keys)
	}

	d = newLiveDevice(t, e)
	d.sync(t)
	if res := e.svc.Purge(ctx, "device_id", testDevice); res.UploadsBefore != 1 || res.UploadsAfter != 0 || res.Error != "" {
		t.Fatalf("purge %+v", res)
	}
	if keys := e.s3.Keys("session-files/"); len(keys) != 0 {
		t.Fatalf("left: %v", keys)
	}
	// The device goes on: told that nothing is known, it starts again.
	_, err := d.put(d.n, d.segmentOf(t, "a", 0, "x"))
	wantError(t, err, http.StatusNotFound, "")
}

// Deleted while a segment was stored: neither its row nor its object stays.
func TestLive_DeletedDuringASegment(t *testing.T) {
	e := newEnv(t, Config{})
	d := newLiveDevice(t, e)
	d.sync(t)
	for _, k := range e.s3.Keys("session-files/live/") { // the deletion's object step
		if err := e.svc.obj.DeleteObject(context.Background(), k); err != nil {
			t.Fatal(err)
		}
	}
	d.files["b.jsonl"] = "x\n"
	_, err := d.put(1, d.segment(t))
	wantError(t, err, http.StatusNotFound, "")
	if f, _ := e.store.GetSessionFile(context.Background(), d.id); f != nil || len(e.s3.Keys("session-files/")) != 0 {
		t.Fatalf("left %+v %v", f, e.s3.Keys("session-files/"))
	}
}

// Finished between the list and the download: the archive is served.
func TestLive_DownloadDuringFinish(t *testing.T) {
	e := newEnv(t, Config{})
	d := newLiveDevice(t, e)
	d.sync(t)
	stale := d.row(t)
	if _, err := d.finish(); err != nil {
		t.Fatal(err)
	}
	dl, err := e.svc.Open(context.Background(), stale)
	if err != nil || dl.Status != models.SessionFileComplete || dl.SHA256 != d.row(t).SHA256 {
		t.Fatalf("%+v %v", dl, err)
	}
	dl.Body.Close()
}

// Mono's DeflateStream writes nothing for an empty file: not a valid deflate
// stream, but an empty file all the same.
func TestLive_EmptyFileDeflatedToNothing(t *testing.T) {
	e := newEnv(t, Config{})
	d := newLiveDevice(t, e)
	d.sync(t)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if _, err := zw.CreateRaw(&zip.FileHeader{Name: "0/" + testRecording + "/empty.jsonl", Method: zip.Deflate}); err != nil {
		t.Fatal(err)
	}
	zw.Close()
	if _, err := d.put(1, buf.Bytes()); err != nil {
		t.Fatal(err)
	}
	d.files["empty.jsonl"] = ""
	sameFiles(t, d.download(t), d.files)
}

// Segments the SDK wrote (SessionFileLiveTests.WriteLiveServerFixture, in the
// Unity Editor) join to what the SDK's whole upload of the same directory
// holds: names, contents, file times.
func TestLive_SDKSegmentsEqualTheWholeUpload(t *testing.T) {
	const dir, recording = "testdata/sdk_live_apm28", "2026-12-22_153042"
	segments, _ := filepath.Glob(dir + "/segment*.zip")
	sort.Strings(segments)
	whole, err := os.ReadFile(dir + "/whole.zip")
	if err != nil || len(segments) < 2 {
		t.Fatalf("fixture: %v %v", segments, err)
	}
	e := newEnv(t, Config{})
	ctx := context.Background()
	req := createReq(newUploadID(t), nil, 0)
	req.RecordingName = recording
	if _, err := e.svc.CreateLive(ctx, req); err != nil {
		t.Fatal(err)
	}
	for n, p := range segments {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.PutSegment(ctx, req.UploadID, n, testDevice, shaHex(data), bytes.NewReader(data)); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
	}
	type entry struct {
		content    string
		time, date uint16
	}
	read := func(data []byte) map[string]entry {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]entry{}
		for _, f := range zr.File {
			rc, _ := f.Open()
			b, err := io.ReadAll(rc)
			if err != nil {
				t.Fatal(err)
			}
			out[f.Name] = entry{string(b), f.ModifiedTime, f.ModifiedDate}
		}
		return out
	}
	want := read(whole)
	fin := FinishRequest{DeviceID: testDevice}
	for name, w := range want {
		fin.Files = append(fin.Files, FinishFile{Path: name, Size: int64(len(w.content)), SHA256: shaHex([]byte(w.content))})
	}
	if st, err := e.svc.Finish(ctx, req.UploadID, fin); err != nil || st.Status != models.SessionFileComplete {
		t.Fatalf("finish %+v %v", st, err)
	}
	f, _ := e.svc.Get(ctx, req.UploadID)
	stored, _ := e.s3.Object(f.ObjectKey)
	got := read(stored)
	if len(got) != len(want) {
		t.Fatalf("%d files, want %d", len(got), len(want))
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s differs (time %d %d, want %d %d)", name, got[name].time, got[name].date, w.time, w.date)
		}
	}
}

// hookStore runs a step just before the next row is inserted: what another
// replica (another lock) or a privacy deletion does meanwhile.
type hookStore struct {
	Store
	before func()
}

func (h *hookStore) InsertSessionFile(ctx context.Context, f models.SessionFile) error {
	if b := h.before; b != nil {
		h.before = nil
		b()
	}
	return h.Store.InsertSessionFile(ctx, f)
}

// Another replica finished the recording while this one still worked on the
// same finish, or on an old segment: the complete recording stays.
func TestLive_LateRequestOfAnotherReplicaKeepsTheCompleteRecording(t *testing.T) {
	for _, late := range []string{"finish", "segment"} {
		e := newEnv(t, Config{})
		d := newLiveDevice(t, e)
		d.sync(t)
		stale := New(nil, e.svc.obj, e.svc.cfg, e.svc.logger)
		stale.now = e.svc.now
		stale.store = &hookStore{Store: e.svc.store, before: func() {
			if st, err := d.finish(); err != nil || st.Status != models.SessionFileComplete {
				t.Fatalf("%s: %+v %v", late, st, err)
			}
		}}
		fresh := d.e
		d2 := *d
		d2.e = &env{svc: stale, store: fresh.store, s3: fresh.s3}
		if late == "finish" {
			if st, err := d2.finish(); err != nil || st.Status != models.SessionFileComplete {
				t.Fatalf("late finish: %+v %v", st, err)
			}
		} else if _, err := d2.put(1, d.segmentOf(t, "late.jsonl", 0, "x")); err != nil {
			t.Fatal(err)
		}
		if r := d.row(t); r.Status != models.SessionFileComplete {
			t.Fatalf("%s: row %+v", late, r)
		}
		sameFiles(t, d.download(t), d.files)
	}
}

// A privacy deletion during the very first segment is not undone.
func TestLive_DeletedDuringTheFirstSegment(t *testing.T) {
	e := newEnv(t, Config{})
	d := newLiveDevice(t, e)
	real := e.svc.store
	e.svc.store = &hookStore{Store: real, before: func() {
		if res := e.svc.Purge(context.Background(), "device_id", testDevice); res.Error != "" || res.UploadsBefore != 1 {
			t.Fatalf("purge %+v", res)
		}
	}}
	_, err := d.put(0, d.segment(t))
	wantError(t, err, http.StatusNotFound, "")
	if f, _ := e.store.GetSessionFile(context.Background(), d.id); f != nil || len(e.s3.Keys("session-files/")) != 0 {
		t.Fatalf("left %+v %v", f, e.s3.Keys("session-files/"))
	}
}

// A connection that died in the middle of a segment does not hold up the retry.
func TestLive_StalledBodyDoesNotBlockTheRetry(t *testing.T) {
	e := newEnv(t, Config{})
	d := newLiveDevice(t, e)
	seg := d.segment(t)
	pr, pw := io.Pipe()
	stalled := make(chan error, 1)
	go func() {
		_, err := e.svc.PutSegment(context.Background(), d.id, 0, testDevice, shaHex(seg), pr)
		stalled <- err
	}()
	if _, err := pw.Write(seg[:10]); err != nil { // returns once it is being read
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := e.svc.PutSegment(ctx, d.id, 0, testDevice, shaHex(seg), bytes.NewReader(seg)); err != nil {
		t.Fatalf("the retry waited: %v", err)
	}
	pw.CloseWithError(io.ErrUnexpectedEOF)
	wantError(t, <-stalled, http.StatusBadRequest, "")
}
