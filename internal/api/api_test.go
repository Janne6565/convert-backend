package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Janne6565/convert-backend/internal/engine"
	"github.com/Janne6565/convert-backend/internal/queue"
	"github.com/Janne6565/convert-backend/internal/store"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == engine.SandboxCommand {
		fmt.Fprintln(os.Stderr, engine.Sandbox(os.Args[2:]))
		os.Exit(126)
	}
	os.Exit(m.Run())
}

type client struct {
	t     *testing.T
	url   string
	queue *queue.Queue
	store *store.Store
}

func start(t *testing.T) *client {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "convert.db"))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(t.Output(), nil))
	q := &queue.Queue{Store: db, DataDir: dir, Retention: time.Hour, HeavySlots: 1, LightSlots: 1, Log: log}
	s := &Server{Store: db, Queue: q, Retention: time.Hour, Log: log}
	q.Changed = s.Notify
	if err := q.Init(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { defer close(stopped); q.Run(ctx) }()
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close(); cancel(); <-stopped; db.Close() })
	return &client{t, srv.URL, q, db}
}

// do sends a request as user and returns the status and body.
func (c *client) do(user, method, path, body string, headers ...string) (int, string) {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.url+"/api/v1"+path, strings.NewReader(body))
	if user != "" {
		req.Header.Set("X-authentik-username", user)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(data)
}

func (c *client) want(status int, user, method, path, body string, headers ...string) string {
	c.t.Helper()
	got, out := c.do(user, method, path, body, headers...)
	if got != status {
		c.t.Fatalf("%s %s: %d, want %d: %s", method, path, got, status, out)
	}
	return out
}

func (c *client) file(raw string) (f fileView) {
	c.t.Helper()
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		c.t.Fatal(err)
	}
	return f
}

func (c *client) create(user, name string, size int) fileView {
	c.t.Helper()
	body, _ := json.Marshal(map[string]any{"name": name, "size": size})
	return c.file(c.want(201, user, "POST", "/files", string(body)))
}

func (c *client) finished(user, id string) conversionView {
	c.t.Helper()
	for range 600 {
		f := c.file(c.want(200, user, "GET", "/files/"+id, ""))
		if last := f.Conversions[len(f.Conversions)-1]; last.Status == store.Done || last.Status == store.Failed {
			return last
		}
		time.Sleep(50 * time.Millisecond)
	}
	c.t.Fatal("never finished")
	return conversionView{}
}

func TestUploadResumesAndConverts(t *testing.T) {
	if _, err := exec.LookPath("bsdtar"); err != nil {
		t.Skip(err)
	}
	c := start(t)
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	w, _ := z.Create("ä.txt")
	w.Write([]byte("hallo"))
	z.Close()
	data := archive.String()

	f := c.create("janne", `C:\Ordner\Fotos 🎤.zip`, len(data))
	if f.Name != "Fotos 🎤.zip" {
		t.Errorf("name %q", f.Name)
	}
	path := "/files/" + f.ID
	// Asked for before the bytes are there.
	if got := c.file(c.want(201, "janne", "POST", path+"/conversions", `{"target":"7z"}`)); got.Conversions[0].Status != store.Waiting {
		t.Errorf("%+v", got.Conversions)
	}
	c.want(200, "janne", "PATCH", path+"/content", data[:50], "Upload-Offset", "0")
	if out := c.want(409, "janne", "PATCH", path+"/content", data[:50], "Upload-Offset", "0"); !strings.Contains(out, "wrong_offset") {
		t.Error(out)
	}
	c.want(400, "janne", "PATCH", path+"/content", data+"more", "Upload-Offset", "50")
	if got := c.file(c.want(200, "janne", "GET", path, "")); got.Uploaded != 50 {
		t.Errorf("uploaded %d", got.Uploaded)
	}
	c.want(200, "janne", "PATCH", path+"/content", data[50:], "Upload-Offset", "50")

	done := c.finished("janne", f.ID)
	if done.Status != store.Done || done.Result.Name != "Fotos 🎤.7z" {
		t.Fatalf("%+v", done)
	}
	if out := c.want(200, "janne", "GET", "/conversions/"+done.ID+"/result", ""); !strings.HasPrefix(out, "7z") {
		t.Errorf("%.20q", out)
	}
	// A second target keeps the first result, and both land in the ZIP.
	c.want(201, "janne", "POST", path+"/conversions", `{"target":"tar.gz"}`)
	c.finished("janne", f.ID)
	all := c.want(200, "janne", "GET", "/results", "")
	r, err := zip.NewReader(strings.NewReader(all), int64(len(all)))
	if err != nil || len(r.File) != 2 {
		t.Fatalf("%v %v", r, err)
	}

	// Someone else sees nothing of it.
	c.want(404, "eve", "GET", path, "")
	c.want(404, "eve", "DELETE", path, "")
	c.want(404, "eve", "GET", "/conversions/"+done.ID+"/result", "")
	c.want(404, "eve", "DELETE", "/conversions/"+done.ID, "")
	c.want(404, "eve", "GET", "/results?conversion="+done.ID, "")

	c.want(204, "janne", "DELETE", path, "")
	c.want(410, "janne", "GET", path, "")
	if _, err := os.Stat(c.queue.Dir(f.ID)); !os.IsNotExist(err) {
		t.Error("contents are still on disk")
	}
}

func TestRefusals(t *testing.T) {
	c := start(t)
	c.want(401, "", "GET", "/files", "")
	c.want(403, "janne", "POST", "/files", `{"name":"a.zip","size":1}`, "Sec-Fetch-Site", "cross-site")
	c.want(415, "janne", "POST", "/files", `{"name":"a.blend","size":1}`)
	c.want(400, "janne", "POST", "/files", `{"name":"a.zip","size":0}`)
	f := c.create("janne", "scan.pdf", 10)
	path := "/files/" + f.ID + "/conversions"
	c.want(400, "janne", "POST", path, `{"target":"docx"}`)
	c.want(400, "janne", "POST", path, `{"target":"png","options":{"dpi":5000}}`)
	c.want(400, "janne", "POST", path, `{"target":"txt","options":{"dpi":100}}`)
	c.want(400, "janne", "POST", path, `{"target":"png","options":{"pageFrom":3,"pageTo":2}}`)

	c.queue.MinFreeBytes = 1 << 60
	if out := c.want(507, "janne", "POST", "/files", `{"name":"a.zip","size":1}`); !strings.Contains(out, "storage_full") {
		t.Error(out)
	}
	if out := c.want(200, "janne", "GET", "/files", ""); !strings.Contains(out, `"acceptingUploads":false`) {
		t.Error(out)
	}
}

func TestExpiry(t *testing.T) {
	c := start(t)
	f := c.create("janne", "a.zip", 10)
	c.want(200, "janne", "PATCH", "/files/"+f.ID+"/content", "12345", "Upload-Offset", "0")
	if err := c.queue.Expire(t.Context(), time.Now().Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	c.want(200, "janne", "GET", "/files/"+f.ID, "")
	if err := c.queue.Expire(t.Context(), time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	c.want(410, "janne", "GET", "/files/"+f.ID, "")
}

// A conversion that was running in two crashed processes must not get a third chance.
func TestRecover(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, now := t.Context(), time.Now()
	db.CreateFile(ctx, store.File{ID: "f", Owner: "janne", Name: "a.zip", Format: "zip", Size: 1, CreatedAt: now, ExpiresAt: now})
	db.MarkReady(ctx, "f")
	if _, err := db.AddConversion(ctx, store.Conversion{ID: "c", FileID: "f", Target: "7z", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []store.Status{store.Queued, store.Failed} {
		if c, err := db.Next(ctx, false); err != nil || c == nil {
			t.Fatal(c, err)
		}
		if err := db.Recover(ctx); err != nil {
			t.Fatal(err)
		}
		if f, _ := db.ByID(ctx, "f"); f.Conversions[0].Status != want {
			t.Fatalf("got %s, want %s", f.Conversions[0].Status, want)
		}
	}
}

func TestEvents(t *testing.T) {
	c := start(t)
	req, _ := http.NewRequestWithContext(t.Context(), "GET", c.url+"/api/v1/events", nil)
	req.Header.Set("X-authentik-username", "janne")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	d := make([]byte, 64<<10)
	next := func() (u update) {
		n, err := res.Body.Read(d)
		if err != nil {
			t.Fatal(err)
		}
		_, data, _ := strings.Cut(string(d[:n]), "data: ")
		if err := json.Unmarshal([]byte(data), &u); err != nil {
			t.Fatal(err, data)
		}
		return u
	}
	if u := next(); !u.Reset || len(u.Files) != 0 {
		t.Fatalf("%+v", u)
	}
	c.create("eve", "b.zip", 5)
	f := c.create("janne", "a.zip", 5)
	if u := next(); u.Reset || len(u.Files) != 1 || !strings.Contains(string(u.Files[0]), f.ID) {
		t.Fatalf("%+v", u)
	}
	c.want(204, "janne", "DELETE", "/files/"+f.ID, "")
	if u := next(); len(u.Removed) != 1 {
		t.Fatalf("%+v", u)
	}
}
