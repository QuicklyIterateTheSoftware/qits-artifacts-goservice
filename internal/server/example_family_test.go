package server_test

// A WORKED FAMILY, kept compiling and tested: the pattern AGENTS.md shows.
// It is not part of the service. It serves /artifacts/example/<repository>/<name>:
// PUT by a CI run (first writer wins), GET and HEAD by any caller.

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

const exampleMount = "/artifacts/example"

func exampleFamily() app.Family {
	return app.Family{Name: "example", Register: func(mux app.Mux, d *app.Deps) {
		d.Guard.Claim(ingress.Surface{Prefix: exampleMount + "/", Methods: []string{http.MethodPut}})
		h := &example{d}
		mux.HandleFunc("PUT "+exampleMount+"/{repository}/{name}", h.put)
		mux.HandleFunc("GET "+exampleMount+"/{repository}/{name}", h.get) // GET also serves HEAD
	}}
}

type example struct{ d *app.Deps }

const exampleCap = 1 << 20

// locate checks the repository and builds the file's path on the volume.
func (h *example) locate(w http.ResponseWriter, r *http.Request) (repo, path string, ok bool) {
	repo = r.PathValue("repository")
	if _, err := repositories.Find(r.Context(), h.d.DB, repo, repositories.DaemonBinaries); err != nil {
		httpkit.Message(w, http.StatusNotFound, "Repository not found: "+repo)
		return "", "", false
	}
	path, err := repositories.Path(repositories.DaemonBinaries, repo, r.PathValue("name"))
	if err != nil { // a segment that could leave the repository
		httpkit.Message(w, http.StatusBadRequest, "bad name")
		return "", "", false
	}
	return repo, path, true
}

func (h *example) put(w http.ResponseWriter, r *http.Request) {
	d := h.d
	repo, path, ok := h.locate(w, r) // the guard has already let only a CI run in
	if !ok {
		return
	}
	// Stream to a temp file on the volume: hashed, capped, with the idle timeout.
	temp, err := d.Volume.Stage(r.Context(), httpkit.Upload(w, r, d.Config.UploadIdleTimeout), blobfs.WriteOptions{MaxBytes: exampleCap})
	var tooLarge *blobfs.TooLargeError
	switch {
	case err == nil:
	case httpkit.UploadFailure(w, err): // the bare 413 of the global ceiling
		return
	case errors.As(err, &tooLarge): // this route's own cap: the 413 with a message
		httpkit.WriteTooLarge(w, tooLarge.Limit)
		return
	default:
		httpkit.Message(w, http.StatusBadRequest, "the upload did not complete")
		return
	}
	// The row and the file, in one step. The first writer of the path wins.
	outcome, _, err := d.Files.Publish(r.Context(), temp, files.New{
		Path: path, Repository: repo, ContentType: r.Header.Get("Content-Type"),
		PublishedBy: ingress.Publisher(r.Context()).Subject,
	}, nil) // the family's own rows would be written in this last argument
	switch {
	case err != nil:
		d.Fail(w, r, "example publish", err)
	case outcome == files.Different:
		httpkit.Message(w, http.StatusForbidden, "already published")
	default: // Created, or Same: the same bytes again are a success
		w.WriteHeader(http.StatusCreated)
	}
}

func (h *example) get(w http.ResponseWriter, r *http.Request) {
	d := h.d
	repo, path, ok := h.locate(w, r)
	if !ok {
		return
	}
	f, row, err := d.Files.Open(r.Context(), path)
	if errors.Is(err, files.ErrNotFound) {
		httpkit.Message(w, http.StatusNotFound, "No such file: "+repo+"/"+r.PathValue("name"))
		return
	}
	if err != nil {
		d.Fail(w, r, "example read", err)
		return
	}
	defer f.Close()
	if row.ContentType != nil {
		w.Header().Set("Content-Type", *row.ContentType)
	}
	w.Header().Set("ETag", `"`+row.Sha256+`"`)
	_ = httpkit.SendFile(w, r, http.StatusOK, f, row.SizeBytes, d.Config.DownloadStallTimeout)
}

func TestExampleFamily(t *testing.T) {
	env := testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), exampleFamily()}})
	ci, agent := env.Idp.CIRun(t), env.Idp.Agent(t)
	send := func(method, path, bearer, body string) (*http.Response, string) {
		req, _ := http.NewRequest(method, env.URL+exampleMount+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/x-new")
		return env.Do(t, req)
	}

	// Publish: only a CI run; the first writer wins; the same bytes again pass.
	if res, _ := send("PUT", "/daemons/new.bin", agent, "one"); res.StatusCode != 403 {
		t.Fatalf("an agent published: %d", res.StatusCode)
	}
	if res, body := send("PUT", "/daemons/new.bin", ci, "one"); res.StatusCode != 201 {
		t.Fatalf("publish: %d %s", res.StatusCode, body)
	}
	if res, _ := send("PUT", "/daemons/new.bin", ci, "one"); res.StatusCode != 201 {
		t.Errorf("the same bytes again: %d", res.StatusCode)
	}
	if res, _ := send("PUT", "/daemons/new.bin", ci, "two"); res.StatusCode != 403 {
		t.Errorf("other bytes: %d", res.StatusCode)
	}
	if res, body := send("PUT", "/daemons/big.bin", ci, strings.Repeat("x", exampleCap+1)); res.StatusCode != 413 || !strings.Contains(body, "message") {
		t.Errorf("over the route's cap: %d %s", res.StatusCode, body)
	}
	if res, _ := send("PUT", "/nope/new.bin", ci, "one"); res.StatusCode != 404 {
		t.Errorf("an unknown repository: %d", res.StatusCode)
	}
	// Serve from the volume.
	res, body := send("GET", "/daemons/new.bin", agent, "")
	if res.StatusCode != 200 || body != "one" || res.Header.Get("Content-Type") != "application/x-new" || res.Header.Get("Content-Length") != "3" {
		t.Errorf("read: %d %q %v", res.StatusCode, body, res.Header)
	}
	if res, body := send("HEAD", "/daemons/new.bin", agent, ""); res.StatusCode != 200 || body != "" || res.Header.Get("Content-Length") != "3" {
		t.Errorf("HEAD: %d %q", res.StatusCode, body)
	}
	row, err := env.Deps.Files.Get(t.Context(), "daemons/daemons/new.bin")
	if err != nil || *row.PublishedBy != "ci-run-1" || row.Source != files.SourcePublish {
		t.Errorf("row: %+v %v", row, err)
	}

	// Absent: a plain 404.
	if res, _ := send("GET", "/daemons/none.bin", agent, ""); res.StatusCode != 404 {
		t.Errorf("absent: %d", res.StatusCode)
	}
}
