package blobfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var ctx = context.Background()

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func put(t *testing.T, s *Store, rel, content string) {
	t.Helper()
	if _, err := s.Write(ctx, rel, strings.NewReader(content), Replace, WriteOptions{}); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

func read(t *testing.T, s *Store, rel string) string {
	t.Helper()
	f, _, err := s.OpenFile(rel)
	if err != nil {
		t.Fatalf("open %s: %v", rel, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// tmpNames lists what is in root/.tmp.
func tmpNames(t *testing.T, s *Store) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(s.Root(), ".tmp"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func wantTmpEmpty(t *testing.T, s *Store) {
	t.Helper()
	if names := tmpNames(t, s); len(names) != 0 {
		t.Fatalf(".tmp is not empty: %v", names)
	}
}

func wantAbsent(t *testing.T, s *Store, rel string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(s.Root(), rel)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s should not exist, lstat: %v", rel, err)
	}
}

func walkRels(t *testing.T, s *Store, rel string) []string {
	t.Helper()
	var rels []string
	if err := s.Walk(rel, func(i Info) error { rels = append(rels, i.Rel); return nil }); err != nil {
		t.Fatal(err)
	}
	return rels
}

func sha256Hex(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func TestOpenMakesDirs(t *testing.T) {
	root := filepath.Join(t.TempDir(), "deep", "data")
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if s.Root() != root {
		t.Fatalf("Root = %q, want %q", s.Root(), root)
	}
	st, err := os.Stat(root)
	if err != nil || !st.IsDir() {
		t.Fatalf("root: %v", err)
	}
	if st.Mode().Perm()&^0o750 != 0 {
		t.Fatalf("root mode %o is wider than 750", st.Mode().Perm())
	}
	st, err = os.Stat(filepath.Join(root, ".tmp"))
	if err != nil || !st.IsDir() {
		t.Fatalf(".tmp: %v", err)
	}
	if st.Mode().Perm() != 0o750 {
		t.Fatalf(".tmp mode %o, want 750", st.Mode().Perm())
	}
	// A second process opens the same root.
	if _, err := Open(root); err != nil {
		t.Fatalf("second Open: %v", err)
	}
}

func TestOpenRelativeRootIsMadeAbsolute(t *testing.T) {
	t.Chdir(t.TempDir())
	s, err := Open("data")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(s.Root()) {
		t.Fatalf("Root %q is not absolute", s.Root())
	}
}

func TestOpenFailsWhenRootIsAFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(file); err == nil {
		t.Fatal("Open on a file: want an error")
	}
}

func TestAbs(t *testing.T) {
	s := open(t)
	got, err := s.Abs("oci")
	if err != nil || got != filepath.Join(s.Root(), "oci") {
		t.Fatalf("Abs = %q, %v", got, err)
	}
	got, err = s.Abs("a/b/c")
	if err != nil || got != filepath.Join(s.Root(), "a", "b", "c") {
		t.Fatalf("Abs = %q, %v", got, err)
	}
	for _, bad := range []string{"", "../x", ".tmp", "/etc"} {
		if _, err := s.Abs(bad); !errors.Is(err, ErrBadPath) {
			t.Errorf("Abs(%q) = %v, want ErrBadPath", bad, err)
		}
	}
}

func TestPing(t *testing.T) {
	s := open(t)
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.Ping(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Ping = %v", err)
	}
	// .tmp replaced by a file.
	tmp := filepath.Join(s.Root(), ".tmp")
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Ping(ctx); err == nil {
		t.Fatal("Ping with .tmp as a file: want an error")
	}
	if err := os.RemoveAll(s.Root()); err != nil {
		t.Fatal(err)
	}
	if err := s.Ping(ctx); err == nil {
		t.Fatal("Ping after the root is removed: want an error")
	}
}

func TestWriteThenRead(t *testing.T) {
	s := open(t)
	content := []byte("the artifact bytes\n")
	rel := "maven/maven/org/example/lib/1.0/lib-1.0.jar"
	before := time.Now().Add(-2 * time.Second)

	info, err := s.Write(ctx, rel, bytes.NewReader(content), CreateOnly,
		WriteOptions{Hashes: []Algorithm{SHA1, MD5, SHA512, SHA256, SHA1}})
	if err != nil {
		t.Fatal(err)
	}
	s1, m5, s512 := sha1.Sum(content), md5.Sum(content), sha512.Sum512(content)
	wantSums := map[Algorithm]string{
		SHA256: sha256Hex(content),
		SHA1:   hex.EncodeToString(s1[:]),
		MD5:    hex.EncodeToString(m5[:]),
		SHA512: hex.EncodeToString(s512[:]),
	}
	if !reflect.DeepEqual(info.Sums, wantSums) {
		t.Fatalf("Sums = %v\nwant   %v", info.Sums, wantSums)
	}
	if info.Rel != rel || info.Size != int64(len(content)) {
		t.Fatalf("Info = %+v", info)
	}
	if info.ModTime.Before(before) || info.ModTime.After(time.Now().Add(2*time.Second)) {
		t.Fatalf("ModTime %v is not about now", info.ModTime)
	}

	f, opened, err := s.OpenFile(rel)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := io.ReadAll(f)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("read back %q, %v", got, err)
	}
	if opened.Rel != rel || opened.Size != info.Size || !opened.ModTime.Equal(info.ModTime) || opened.Sums != nil {
		t.Fatalf("OpenFile Info = %+v, Write Info = %+v", opened, info)
	}
	stat, err := s.Stat(rel)
	if err != nil {
		t.Fatal(err)
	}
	if stat.Rel != rel || stat.Size != info.Size || !stat.ModTime.Equal(info.ModTime) || stat.Sums != nil {
		t.Fatalf("Stat = %+v", stat)
	}

	// Mode bits: file 0640, every made parent 0750.
	st, err := os.Lstat(filepath.Join(s.Root(), rel))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode() != 0o640 {
		t.Fatalf("file mode %v, want -rw-r-----", st.Mode())
	}
	for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
		st, err := os.Lstat(filepath.Join(s.Root(), dir))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o750 || !st.IsDir() {
			t.Fatalf("dir %s mode %v, want drwxr-x---", dir, st.Mode())
		}
	}
	wantTmpEmpty(t, s)
}

func TestWriteDefaultsToSHA256Only(t *testing.T) {
	s := open(t)
	info, err := s.Write(ctx, "a/b", strings.NewReader("x"), CreateOnly, WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[Algorithm]string{SHA256: sha256Hex([]byte("x"))}
	if !reflect.DeepEqual(info.Sums, want) {
		t.Fatalf("Sums = %v, want %v", info.Sums, want)
	}
}

func TestWriteEmptyBodyAndTopLevelFile(t *testing.T) {
	s := open(t)
	info, err := s.Write(ctx, "empty", strings.NewReader(""), CreateOnly, WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != 0 || info.Sums[SHA256] != sha256Hex(nil) {
		t.Fatalf("Info = %+v", info)
	}
	if got := read(t, s, "empty"); got != "" {
		t.Fatalf("content %q", got)
	}
}

func TestUnknownAlgorithm(t *testing.T) {
	s := open(t)
	_, err := s.Write(ctx, "a", strings.NewReader("x"), CreateOnly, WriteOptions{Hashes: []Algorithm{"crc32"}})
	if err == nil {
		t.Fatal("want an error for an unknown algorithm")
	}
	wantAbsent(t, s, "a")
	wantTmpEmpty(t, s)
}

// countingReader counts the bytes handed out.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func TestMaxBytes(t *testing.T) {
	const limit = 300_000 // more than one copy buffer
	s := open(t)

	t.Run("exactly at the cap passes", func(t *testing.T) {
		body := bytes.Repeat([]byte("x"), limit)
		info, err := s.Write(ctx, "cap/at", bytes.NewReader(body), CreateOnly, WriteOptions{MaxBytes: limit})
		if err != nil {
			t.Fatal(err)
		}
		if info.Size != limit || info.Sums[SHA256] != sha256Hex(body) {
			t.Fatalf("Info = %+v", info)
		}
	})

	t.Run("one byte over is refused", func(t *testing.T) {
		src := &countingReader{r: bytes.NewReader(make([]byte, limit+1))}
		_, err := s.Write(ctx, "cap/over", src, CreateOnly, WriteOptions{MaxBytes: limit})
		var tooLarge *TooLargeError
		if !errors.As(err, &tooLarge) {
			t.Fatalf("error = %v, want *TooLargeError", err)
		}
		if tooLarge.Limit != limit {
			t.Fatalf("Limit = %d, want %d", tooLarge.Limit, limit)
		}
		if got, want := err.Error(), "Upload exceeds the repository type's size cap of 300000 bytes"; got != want {
			t.Fatalf("message %q, want %q", got, want)
		}
		wantAbsent(t, s, "cap/over")
		wantTmpEmpty(t, s)
	})

	t.Run("reads at most cap plus one byte", func(t *testing.T) {
		src := &countingReader{r: bytes.NewReader(make([]byte, 10*limit))}
		_, err := s.Stage(ctx, src, WriteOptions{MaxBytes: limit})
		var tooLarge *TooLargeError
		if !errors.As(err, &tooLarge) {
			t.Fatalf("error = %v, want *TooLargeError", err)
		}
		if src.n > limit+1 {
			t.Fatalf("read %d bytes of the source, want at most %d", src.n, limit+1)
		}
		wantTmpEmpty(t, s)
	})
}

func TestDigestMismatch(t *testing.T) {
	s := open(t)
	body := "some bytes"
	wrong := sha256Hex([]byte("other bytes"))
	_, err := s.Write(ctx, "d/file", strings.NewReader(body), CreateOnly, WriteOptions{SHA256: wrong})
	if !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("error = %v, want ErrDigestMismatch", err)
	}
	wantAbsent(t, s, "d/file")
	wantAbsent(t, s, "d")
	wantTmpEmpty(t, s)

	if _, err := s.Write(ctx, "d/file", strings.NewReader(body), CreateOnly,
		WriteOptions{SHA256: sha256Hex([]byte(body))}); err != nil {
		t.Fatalf("right digest: %v", err)
	}
}

func TestSizeMismatch(t *testing.T) {
	s := open(t)
	cases := []struct {
		name string
		body string
		o    WriteOptions
		ok   bool
	}{
		{"right size", "12345", WriteOptions{Size: 5}, true},
		{"too short", "1234", WriteOptions{Size: 5}, false},
		{"too long", "123456", WriteOptions{Size: 5}, false},
		{"zero is not checked", "12345", WriteOptions{Size: 0}, true},
		{"negative is not checked", "12345", WriteOptions{Size: -1}, true},
		{"empty expected, empty given", "", WriteOptions{CheckSize: true}, true},
		{"empty expected, bytes given", "1", WriteOptions{CheckSize: true}, false},
		{"CheckSize with a size", "123", WriteOptions{Size: 3, CheckSize: true}, true},
		{"CheckSize with a wrong size", "123", WriteOptions{Size: 4, CheckSize: true}, false},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rel := fmt.Sprintf("size/%d", i)
			_, err := s.Write(ctx, rel, strings.NewReader(c.body), CreateOnly, c.o)
			if c.ok {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrSizeMismatch) {
				t.Fatalf("error = %v, want ErrSizeMismatch", err)
			}
			wantAbsent(t, s, rel)
			wantTmpEmpty(t, s)
		})
	}
}

// failingReader gives n bytes, then err.
type failingReader struct {
	n   int
	err error
}

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n == 0 {
		return 0, f.err
	}
	n := min(len(p), f.n)
	f.n -= n
	return n, nil
}

func TestReaderFailsMidway(t *testing.T) {
	s := open(t)
	boom := errors.New("connection reset")
	_, err := s.Write(ctx, "r/file", &failingReader{n: 500_000, err: boom}, CreateOnly, WriteOptions{})
	if !errors.Is(err, boom) {
		t.Fatalf("error = %v, want the reader's error", err)
	}
	wantAbsent(t, s, "r/file")
	wantAbsent(t, s, "r")
	wantTmpEmpty(t, s)

	// A reader that gives its last bytes together with the error.
	_, err = s.Stage(ctx, io.MultiReader(strings.NewReader("abc"), &failingReader{err: io.ErrUnexpectedEOF}), WriteOptions{})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("error = %v, want ErrUnexpectedEOF", err)
	}
	wantTmpEmpty(t, s)
}

func TestContextCancelled(t *testing.T) {
	s := open(t)

	t.Run("before the first read", func(t *testing.T) {
		c, cancel := context.WithCancel(ctx)
		cancel()
		src := &countingReader{r: strings.NewReader("data")}
		_, err := s.Write(c, "c/file", src, CreateOnly, WriteOptions{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if src.n != 0 {
			t.Fatalf("read %d bytes after the cancel", src.n)
		}
		wantAbsent(t, s, "c")
		wantTmpEmpty(t, s)
	})

	t.Run("between reads", func(t *testing.T) {
		c, cancel := context.WithCancel(ctx)
		defer cancel()
		// An endless body: only the cancel can stop the copy.
		src := &countingReader{r: readerFunc(func(p []byte) (int, error) {
			cancel()
			return len(p), nil
		})}
		_, err := s.Write(c, "c/file", src, CreateOnly, WriteOptions{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if src.n > copyBufBytes {
			t.Fatalf("read %d bytes, want one buffer at most", src.n)
		}
		wantAbsent(t, s, "c")
		wantTmpEmpty(t, s)
	})

	t.Run("deadline", func(t *testing.T) {
		c, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		src := readerFunc(func(p []byte) (int, error) {
			time.Sleep(5 * time.Millisecond)
			return len(p), nil
		})
		if _, err := s.Stage(c, src, WriteOptions{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
		wantTmpEmpty(t, s)
	})
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestCreateOnlyFirstWriterWins(t *testing.T) {
	s := open(t)
	rel := "npm/npm/@scope/name/-/name-1.0.0.tgz"
	if _, err := s.Write(ctx, rel, strings.NewReader("first"), CreateOnly, WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err := s.Write(ctx, rel, strings.NewReader("second"), CreateOnly, WriteOptions{})
	if !errors.Is(err, ErrExists) {
		t.Fatalf("error = %v, want ErrExists", err)
	}
	if got := read(t, s, rel); got != "first" {
		t.Fatalf("content %q, want the first writer's", got)
	}
	wantTmpEmpty(t, s)
}

func TestReplaceKeepsOldReader(t *testing.T) {
	s := open(t)
	rel := "go/go/qits.wohlben.eu/x/@v/list"
	oldBody := strings.Repeat("old ", 100_000)
	put(t, s, rel, oldBody)

	f, _, err := s.OpenFile(rel)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	head := make([]byte, 10)
	if _, err := io.ReadFull(f, head); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Write(ctx, rel, strings.NewReader("new"), Replace, WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s, rel); got != "new" {
		t.Fatalf("content %q, want the new bytes", got)
	}
	rest, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(head)+string(rest) != oldBody {
		t.Fatalf("the old reader got %d bytes that are not the old body", len(head)+len(rest))
	}
	wantTmpEmpty(t, s)
}

func TestTemp(t *testing.T) {
	s := open(t)
	body := "staged bytes"
	tmp, err := s.Stage(ctx, strings.NewReader(body), WriteOptions{Hashes: []Algorithm{MD5}})
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Discard()

	m5 := md5.Sum([]byte(body))
	if tmp.Size() != int64(len(body)) {
		t.Fatalf("Size = %d", tmp.Size())
	}
	if tmp.SHA256() != sha256Hex([]byte(body)) || tmp.Sum(SHA256) != tmp.SHA256() {
		t.Fatalf("SHA256 = %q", tmp.SHA256())
	}
	if tmp.Sum(MD5) != hex.EncodeToString(m5[:]) {
		t.Fatalf("MD5 = %q", tmp.Sum(MD5))
	}
	if tmp.Sum(SHA1) != "" || tmp.Sum(SHA512) != "" {
		t.Fatal("a digest that was not asked for must be empty")
	}

	// Staged, not visible.
	if names := tmpNames(t, s); len(names) != 1 {
		t.Fatalf(".tmp holds %v, want one file", names)
	}
	if rels := walkRels(t, s, ""); len(rels) != 0 {
		t.Fatalf("Walk sees %v before the commit", rels)
	}
	f, err := tmp.Open()
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	f.Close()
	if string(got) != body {
		t.Fatalf("Open read %q", got)
	}

	// A bad path or mode does not use up the temp file.
	if err := tmp.Commit("../escape", CreateOnly); !errors.Is(err, ErrBadPath) {
		t.Fatalf("Commit bad path = %v", err)
	}
	if err := tmp.Commit("x/y", Mode(7)); err == nil {
		t.Fatal("Commit with an unknown mode: want an error")
	}
	if err := tmp.Commit("x/y", CreateOnly); err != nil {
		t.Fatal(err)
	}
	wantTmpEmpty(t, s)
	if got := read(t, s, "x/y"); got != body {
		t.Fatalf("content %q", got)
	}

	// Commit works once; Discard after it does nothing.
	if err := tmp.Commit("x/z", CreateOnly); err == nil {
		t.Fatal("second Commit: want an error")
	}
	wantAbsent(t, s, "x/z")
	if _, err := tmp.Open(); err == nil {
		t.Fatal("Open after Commit: want an error")
	}
	tmp.Discard()
	tmp.Discard()
	if got := read(t, s, "x/y"); got != body {
		t.Fatalf("Discard after Commit changed the file: %q", got)
	}
}

func TestTempDiscard(t *testing.T) {
	s := open(t)
	tmp, err := s.Stage(ctx, strings.NewReader("x"), WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tmp.Discard()
	tmp.Discard()
	wantTmpEmpty(t, s)
	if err := tmp.Commit("a", CreateOnly); err == nil {
		t.Fatal("Commit after Discard: want an error")
	}
	wantAbsent(t, s, "a")
}

func TestCommitExistsRemovesTemp(t *testing.T) {
	s := open(t)
	put(t, s, "a/b", "first")
	tmp, err := s.Stage(ctx, strings.NewReader("second"), WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := tmp.Commit("a/b", CreateOnly); !errors.Is(err, ErrExists) {
		t.Fatalf("error = %v, want ErrExists", err)
	}
	wantTmpEmpty(t, s)
	if got := read(t, s, "a/b"); got != "first" {
		t.Fatalf("content %q", got)
	}
}

func TestCommitOntoDirectoryFails(t *testing.T) {
	s := open(t)
	put(t, s, "a/b/c", "x")
	for _, mode := range []Mode{CreateOnly, Replace} {
		_, err := s.Write(ctx, "a/b", strings.NewReader("y"), mode, WriteOptions{})
		if err == nil {
			t.Fatalf("mode %d onto a directory: want an error", mode)
		}
		wantTmpEmpty(t, s)
	}
	// A file where a parent directory is needed.
	if _, err := s.Write(ctx, "a/b/c/d", strings.NewReader("y"), CreateOnly, WriteOptions{}); err == nil {
		t.Fatal("a file as parent: want an error")
	}
	wantTmpEmpty(t, s)
	if got := read(t, s, "a/b/c"); got != "x" {
		t.Fatalf("content %q", got)
	}
}

// raceBody is a body no other writer has: its own byte and its own length.
func raceBody(i int) []byte {
	return bytes.Repeat([]byte{byte('A' + i)}, 200_000+i)
}

// wholeBody reports which writer's complete body b is, or -1.
func wholeBody(b []byte) int {
	if len(b) < 200_000 {
		return -1
	}
	i := len(b) - 200_000
	if !bytes.Equal(b, raceBody(i)) {
		return -1
	}
	return i
}

func TestRaceCreateOnly(t *testing.T) {
	const writers = 32
	root := filepath.Join(t.TempDir(), "data")
	stores := make([]*Store, 2) // two processes on one volume
	for i := range stores {
		s, err := Open(root)
		if err != nil {
			t.Fatal(err)
		}
		stores[i] = s
	}
	const rel = "maven/maven/org/example/lib/1.0/lib-1.0.jar"

	start := make(chan struct{})
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			<-start
			_, errs[i] = stores[i%2].Write(ctx, rel, bytes.NewReader(raceBody(i)), CreateOnly, WriteOptions{})
		})
	}
	close(start)
	wg.Wait()

	winner := -1
	for i, err := range errs {
		switch {
		case err == nil && winner >= 0:
			t.Fatalf("writers %d and %d both won", winner, i)
		case err == nil:
			winner = i
		case !errors.Is(err, ErrExists):
			t.Fatalf("writer %d: %v, want ErrExists", i, err)
		}
	}
	if winner < 0 {
		t.Fatal("no writer won")
	}
	if got := wholeBody([]byte(read(t, stores[0], rel))); got != winner {
		t.Fatalf("the file holds the body of writer %d, the winner is %d", got, winner)
	}
	wantTmpEmpty(t, stores[0])
}

func TestRaceReplace(t *testing.T) {
	const writers = 32
	root := filepath.Join(t.TempDir(), "data")
	stores := make([]*Store, 2)
	for i := range stores {
		s, err := Open(root)
		if err != nil {
			t.Fatal(err)
		}
		stores[i] = s
	}
	const rel = "npm/npm/name/packument.json"
	put(t, stores[0], rel, string(raceBody(0)))

	// A reader checks all through the race that it only ever sees one
	// writer's complete body.
	stop := make(chan struct{})
	readerDone := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				readerDone <- nil
				return
			default:
			}
			f, _, err := stores[1].OpenFile(rel)
			if err != nil {
				readerDone <- err
				return
			}
			b, err := io.ReadAll(f)
			f.Close()
			if err != nil {
				readerDone <- err
				return
			}
			if wholeBody(b) < 0 {
				readerDone <- fmt.Errorf("read a mixed or cut body of %d bytes", len(b))
				return
			}
		}
	}()

	start := make(chan struct{})
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			<-start
			for range 5 {
				if _, err := stores[i%2].Write(ctx, rel, bytes.NewReader(raceBody(i)), Replace, WriteOptions{}); err != nil {
					errs[i] = err
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
	close(stop)
	if err := <-readerDone; err != nil {
		t.Fatalf("reader: %v", err)
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("writer %d: %v", i, err)
		}
	}
	if got := wholeBody([]byte(read(t, stores[0], rel))); got < 0 {
		t.Fatal("the file does not hold one writer's complete body")
	}
	wantTmpEmpty(t, stores[0])
}

func TestCrashBetweenTempAndCommit(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	// Stage, then "crash": the Temp is dropped with no Commit and no Discard.
	if _, err := s.Stage(ctx, strings.NewReader("never committed"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	const rel = "docs/site/index.html"
	wantAbsent(t, s, rel)

	// The next process starts.
	s, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Exists(rel); err != nil || ok {
		t.Fatalf("Exists = %v, %v", ok, err)
	}
	if rels := walkRels(t, s, ""); len(rels) != 0 {
		t.Fatalf("Walk sees %v", rels)
	}
	names := tmpNames(t, s)
	if len(names) != 1 {
		t.Fatalf(".tmp holds %v, want the one stranded file", names)
	}

	// Young: it may belong to the other process. It stays.
	if n, err := s.CleanTemp(24 * time.Hour); err != nil || n != 0 {
		t.Fatalf("CleanTemp(24h) = %d, %v; want 0", n, err)
	}
	if got := tmpNames(t, s); len(got) != 1 {
		t.Fatalf(".tmp holds %v after a clean that should keep it", got)
	}

	// Old: it goes.
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(root, ".tmp", names[0]), old, old); err != nil {
		t.Fatal(err)
	}
	if n, err := s.CleanTemp(24 * time.Hour); err != nil || n != 1 {
		t.Fatalf("CleanTemp(24h) = %d, %v; want 1", n, err)
	}
	wantTmpEmpty(t, s)
	if err := s.Ping(ctx); err != nil {
		t.Fatalf("CleanTemp must keep .tmp itself: %v", err)
	}
}

func TestCleanTempMixed(t *testing.T) {
	s := open(t)
	tmp := filepath.Join(s.Root(), ".tmp")
	old := time.Now().Add(-time.Hour)

	// An old file, an old tree left by a DeleteTree that crashed, a young file.
	if err := os.WriteFile(filepath.Join(tmp, "stage-old"), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "del-old", "tree", "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "del-old", "tree", "sub", "f"), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"stage-old", "del-old"} {
		if err := os.Chtimes(filepath.Join(tmp, name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	young, err := s.Stage(ctx, strings.NewReader("in flight"), WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer young.Discard()
	put(t, s, "kept/file", "stored")

	n, err := s.CleanTemp(time.Minute)
	if err != nil || n != 2 {
		t.Fatalf("CleanTemp = %d, %v; want 2", n, err)
	}
	if names := tmpNames(t, s); len(names) != 1 || !strings.HasPrefix(names[0], "stage-") || names[0] == "stage-old" {
		t.Fatalf(".tmp holds %v, want only the young file", names)
	}
	// The young one still commits, and stored files are untouched.
	if err := young.Commit("kept/young", CreateOnly); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s, "kept/file"); got != "stored" {
		t.Fatalf("content %q", got)
	}
	// An age of zero takes everything.
	if _, err := s.Stage(ctx, strings.NewReader("x"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if n, err := s.CleanTemp(0); err != nil || n != 1 {
		t.Fatalf("CleanTemp(0) = %d, %v; want 1", n, err)
	}
}

func TestCommitAfterTempWasCleaned(t *testing.T) {
	s := open(t)
	tmp, err := s.Stage(ctx, strings.NewReader("x"), WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if n, err := s.CleanTemp(0); err != nil || n != 1 {
		t.Fatalf("CleanTemp = %d, %v", n, err)
	}
	for _, mode := range []Mode{CreateOnly, Replace} {
		if err := tmp.Commit("a/b", mode); err == nil {
			t.Fatalf("mode %d: Commit of a removed temp file: want an error", mode)
		}
	}
	wantAbsent(t, s, "a/b")
}

func TestDelete(t *testing.T) {
	s := open(t)
	put(t, s, "a/b/c/file", "x")
	put(t, s, "a/sibling", "y")
	put(t, s, "top", "z")

	// Empty parents go, up to the one that still has a sibling.
	if err := s.Delete("a/b/c/file"); err != nil {
		t.Fatal(err)
	}
	wantAbsent(t, s, "a/b")
	if got := read(t, s, "a/sibling"); got != "y" {
		t.Fatalf("sibling %q", got)
	}

	// The last file under "a": every parent goes, the root and .tmp stay.
	if err := s.Delete("a/sibling"); err != nil {
		t.Fatal(err)
	}
	wantAbsent(t, s, "a")
	if err := s.Delete("top"); err != nil {
		t.Fatal(err)
	}
	if err := s.Ping(ctx); err != nil {
		t.Fatalf("root or .tmp is gone: %v", err)
	}
	entries, err := os.ReadDir(s.Root())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != ".tmp" {
		t.Fatalf("root holds %v, want only .tmp", entries)
	}

	// Absent is nil, also when the parents are absent.
	for _, rel := range []string{"top", "no/such/file"} {
		if err := s.Delete(rel); err != nil {
			t.Fatalf("Delete(%q) of an absent file = %v", rel, err)
		}
	}
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteLeavesDirectories(t *testing.T) {
	s := open(t)
	put(t, s, "a/b/file", "x")
	// "a/b" is a directory, not a file: nothing is removed.
	if err := s.Delete("a/b"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s, "a/b/file"); got != "x" {
		t.Fatalf("content %q", got)
	}
	// An empty directory is not a file either.
	if err := os.Mkdir(filepath.Join(s.Root(), "a", "empty"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("a/empty"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Root(), "a", "empty")); err != nil {
		t.Fatalf("Delete removed an empty directory: %v", err)
	}
	// A path below a file.
	if err := s.Delete("a/b/file/below"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s, "a/b/file"); got != "x" {
		t.Fatalf("content %q", got)
	}
}

func TestDeleteRemovesSymlinkNotItsTarget(t *testing.T) {
	s := open(t)
	put(t, s, "a/real", "x")
	if err := os.Symlink(filepath.Join(s.Root(), "a", "real"), filepath.Join(s.Root(), "a", "link")); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("a/link"); err != nil {
		t.Fatal(err)
	}
	wantAbsent(t, s, "a/link")
	if got := read(t, s, "a/real"); got != "x" {
		t.Fatalf("content %q", got)
	}
}

// Delete removes a directory when it is empty. A Commit into that directory
// at the same moment must still succeed, and its file must be there.
func TestDeleteRacesCommit(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	const rounds = 400
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for _, name := range []string{"one", "two", "three", "four"} {
		s, err := Open(root) // each worker is its own "process"
		if err != nil {
			t.Fatal(err)
		}
		mode := CreateOnly
		if name == "two" || name == "four" {
			mode = Replace
		}
		wg.Go(func() {
			rel := "deep/er/dir/" + name
			for i := range rounds {
				body := fmt.Sprintf("%s-%d", name, i)
				if _, err := s.Write(ctx, rel, strings.NewReader(body), mode, WriteOptions{}); err != nil {
					errs <- fmt.Errorf("round %d: commit %s: %w", i, rel, err)
					return
				}
				f, _, err := s.OpenFile(rel)
				if err != nil {
					errs <- fmt.Errorf("round %d: %s is not there after its commit: %w", i, rel, err)
					return
				}
				got, _ := io.ReadAll(f)
				f.Close()
				if string(got) != body {
					errs <- fmt.Errorf("round %d: %s holds %q, want %q", i, rel, got, body)
					return
				}
				if err := s.Delete(rel); err != nil {
					errs <- fmt.Errorf("round %d: delete %s: %w", i, rel, err)
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	wantAbsent(t, s, "deep")
	wantTmpEmpty(t, s)
}

func TestDeleteTree(t *testing.T) {
	s := open(t)
	put(t, s, "docs/site/v1/index.html", "1")
	put(t, s, "docs/site/v1/css/a.css", "2")
	put(t, s, "docs/site/v1/css/img/b.png", "3")
	put(t, s, "docs/site/v2/index.html", "4")

	if err := s.DeleteTree("docs/site/v1"); err != nil {
		t.Fatal(err)
	}
	wantAbsent(t, s, "docs/site/v1")
	if got := walkRels(t, s, ""); !reflect.DeepEqual(got, []string{"docs/site/v2/index.html"}) {
		t.Fatalf("left: %v", got)
	}
	wantTmpEmpty(t, s)

	// The last tree: the empty parents go too.
	if err := s.DeleteTree("docs/site/v2"); err != nil {
		t.Fatal(err)
	}
	wantAbsent(t, s, "docs")
	wantTmpEmpty(t, s)

	// Absent is nil.
	for _, rel := range []string{"docs/site/v1", "nothing"} {
		if err := s.DeleteTree(rel); err != nil {
			t.Fatalf("DeleteTree(%q) of an absent tree = %v", rel, err)
		}
	}
	wantTmpEmpty(t, s)

	// A single file works too.
	put(t, s, "one/file", "x")
	if err := s.DeleteTree("one/file"); err != nil {
		t.Fatal(err)
	}
	wantAbsent(t, s, "one")
	wantTmpEmpty(t, s)
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"", ".tmp", "a/.."} {
		if err := s.DeleteTree(bad); !errors.Is(err, ErrBadPath) {
			t.Errorf("DeleteTree(%q) = %v, want ErrBadPath", bad, err)
		}
	}
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestWalk(t *testing.T) {
	s := open(t)
	files := map[string]string{
		"b/2":       "22",
		"a/b":       "1",
		"a-b":       "333",
		"a/c/d":     "4444",
		"a.b":       "55555",
		"a/c.txt":   "6",
		"c":         "",
		"b/1/z":     "7",
		"b/1/.keep": "8",
	}
	for rel, body := range files {
		put(t, s, rel, body)
	}
	// Things Walk must not report: a staged temp file, a symlink, an empty directory.
	tmp, err := s.Stage(ctx, strings.NewReader("staged"), WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Discard()
	if err := os.Symlink(filepath.Join(s.Root(), "c"), filepath.Join(s.Root(), "b", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.Root(), "empty"), 0o750); err != nil {
		t.Fatal(err)
	}

	// Byte order of the full paths.
	want := []string{"a-b", "a.b", "a/b", "a/c.txt", "a/c/d", "b/1/.keep", "b/1/z", "b/2", "c"}
	var got []string
	err = s.Walk("", func(i Info) error {
		got = append(got, i.Rel)
		if i.Size != int64(len(files[i.Rel])) {
			t.Errorf("%s: Size %d, want %d", i.Rel, i.Size, len(files[i.Rel]))
		}
		if i.ModTime.IsZero() || i.Sums != nil {
			t.Errorf("%s: Info %+v", i.Rel, i)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Walk order\n got %v\nwant %v", got, want)
	}

	// A subtree; paths stay relative to the root.
	if got := walkRels(t, s, "a"); !reflect.DeepEqual(got, []string{"a/b", "a/c.txt", "a/c/d"}) {
		t.Fatalf("Walk(a) = %v", got)
	}
	if got := walkRels(t, s, "b/1"); !reflect.DeepEqual(got, []string{"b/1/.keep", "b/1/z"}) {
		t.Fatalf("Walk(b/1) = %v", got)
	}
	// A single file.
	if got := walkRels(t, s, "a/c.txt"); !reflect.DeepEqual(got, []string{"a/c.txt"}) {
		t.Fatalf("Walk(a/c.txt) = %v", got)
	}
	// Absent, and a path below a file: no files, no error.
	for _, rel := range []string{"nothing/here", "c/below", "empty"} {
		if got := walkRels(t, s, rel); len(got) != 0 {
			t.Fatalf("Walk(%q) = %v", rel, got)
		}
	}
	// A symlink is not walked through.
	if got := walkRels(t, s, "b/link"); len(got) != 0 {
		t.Fatalf("Walk(b/link) = %v", got)
	}

	// SkipAll stops quietly.
	got = nil
	err = s.Walk("", func(i Info) error {
		got = append(got, i.Rel)
		if len(got) == 4 {
			return fs.SkipAll
		}
		return nil
	})
	if err != nil || !reflect.DeepEqual(got, want[:4]) {
		t.Fatalf("SkipAll: %v, %v", got, err)
	}
	if err := s.Walk("a/b", func(Info) error { return fs.SkipAll }); err != nil {
		t.Fatalf("SkipAll on a single file: %v", err)
	}

	// Any other error stops the walk and comes back.
	boom := errors.New("boom")
	calls := 0
	err = s.Walk("", func(Info) error { calls++; return boom })
	if !errors.Is(err, boom) || calls != 1 {
		t.Fatalf("error = %v after %d calls", err, calls)
	}

	for _, bad := range []string{".tmp", "../x", "a//b"} {
		if err := s.Walk(bad, func(Info) error { return nil }); !errors.Is(err, ErrBadPath) {
			t.Errorf("Walk(%q) = %v, want ErrBadPath", bad, err)
		}
	}
}

func TestTreeSize(t *testing.T) {
	s := open(t)
	put(t, s, "r/a", "12345")
	put(t, s, "r/b/c", "123")
	put(t, s, "r/b/d", "")
	put(t, s, "other/e", "1234567")
	tmp, err := s.Stage(ctx, strings.NewReader("staged bytes do not count"), WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Discard()

	cases := []struct {
		rel          string
		files, bytes int64
	}{
		{"r", 3, 8},
		{"r/b", 2, 3},
		{"r/a", 1, 5},
		{"", 4, 15},
		{"absent", 0, 0},
	}
	for _, c := range cases {
		files, n, err := s.TreeSize(c.rel)
		if err != nil || files != c.files || n != c.bytes {
			t.Errorf("TreeSize(%q) = %d, %d, %v; want %d, %d", c.rel, files, n, err, c.files, c.bytes)
		}
	}
	if _, _, err := s.TreeSize("../x"); !errors.Is(err, ErrBadPath) {
		t.Fatalf("TreeSize bad path = %v", err)
	}
}

func TestUsage(t *testing.T) {
	s := open(t)
	u, err := s.Usage()
	if err != nil {
		t.Fatal(err)
	}
	if u.TotalBytes == 0 {
		t.Fatal("TotalBytes is 0")
	}
	if u.FreeBytes > u.TotalBytes || u.AvailableBytes > u.FreeBytes {
		t.Fatalf("Usage = %+v: want available <= free <= total", u)
	}
	if err := os.RemoveAll(s.Root()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Usage(); err == nil {
		t.Fatal("Usage after the root is removed: want an error")
	}
}

func TestSHA256Of(t *testing.T) {
	s := open(t)
	body := bytes.Repeat([]byte("0123456789"), 50_000) // several buffers
	if _, err := s.Write(ctx, "h/file", bytes.NewReader(body), CreateOnly, WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err := s.SHA256Of(ctx, "h/file")
	if err != nil || got != sha256Hex(body) {
		t.Fatalf("SHA256Of = %q, %v", got, err)
	}
	if _, err := s.SHA256Of(ctx, "h/absent"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("absent: %v, want ErrNotFound", err)
	}
	if _, err := s.SHA256Of(ctx, "h"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("directory: %v, want ErrNotFound", err)
	}
	if _, err := s.SHA256Of(ctx, "h/../x"); !errors.Is(err, ErrBadPath) {
		t.Fatalf("bad path: %v, want ErrBadPath", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.SHA256Of(cancelled, "h/file"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v, want context.Canceled", err)
	}
}

func TestExistsAndStat(t *testing.T) {
	s := open(t)
	put(t, s, "e/file", "x")
	cases := []struct {
		rel  string
		want bool
	}{
		{"e/file", true},
		{"e/absent", false},
		{"e", false},            // a directory
		{"e/file/below", false}, // below a file
		{"no/such/dir/file", false},
	}
	for _, c := range cases {
		got, err := s.Exists(c.rel)
		if err != nil || got != c.want {
			t.Errorf("Exists(%q) = %v, %v; want %v", c.rel, got, err, c.want)
		}
		_, err = s.Stat(c.rel)
		if c.want && err != nil || !c.want && !errors.Is(err, ErrNotFound) {
			t.Errorf("Stat(%q) = %v", c.rel, err)
		}
		f, _, err := s.OpenFile(c.rel)
		if err == nil {
			f.Close()
		}
		if c.want && err != nil || !c.want && !errors.Is(err, ErrNotFound) {
			t.Errorf("OpenFile(%q) = %v", c.rel, err)
		}
	}
	if ok, err := s.Exists("../x"); !errors.Is(err, ErrBadPath) || ok {
		t.Fatalf("Exists bad path = %v, %v", ok, err)
	}
}

func TestSymlinkAtTarget(t *testing.T) {
	s := open(t)
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("outside the volume"), 0o600); err != nil {
		t.Fatal(err)
	}
	put(t, s, "s/real", "x")
	link := filepath.Join(s.Root(), "s", "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(s.Root(), "s", "dangling")
	if err := os.Symlink(filepath.Join(s.Root(), "s", "nowhere"), dangling); err != nil {
		t.Fatal(err)
	}

	for _, rel := range []string{"s/link", "s/dangling"} {
		if f, _, err := s.OpenFile(rel); !errors.Is(err, ErrNotFound) {
			if err == nil {
				f.Close()
			}
			t.Errorf("OpenFile(%q) = %v, want ErrNotFound", rel, err)
		}
		if _, err := s.Stat(rel); !errors.Is(err, ErrNotFound) {
			t.Errorf("Stat(%q) = %v, want ErrNotFound", rel, err)
		}
		if ok, err := s.Exists(rel); err != nil || ok {
			t.Errorf("Exists(%q) = %v, %v", rel, ok, err)
		}
		if _, err := s.SHA256Of(ctx, rel); !errors.Is(err, ErrNotFound) {
			t.Errorf("SHA256Of(%q) = %v, want ErrNotFound", rel, err)
		}
		// CreateOnly: the symlink counts as "already there" and is not followed.
		if _, err := s.Write(ctx, rel, strings.NewReader("new"), CreateOnly, WriteOptions{}); !errors.Is(err, ErrExists) {
			t.Errorf("CreateOnly onto %q = %v, want ErrExists", rel, err)
		}
	}
	wantAbsent(t, s, "s/nowhere")

	// Replace swaps the symlink itself for the file. The link's target stays as it was.
	if _, err := s.Write(ctx, "s/link", strings.NewReader("new"), Replace, WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s, "s/link"); got != "new" {
		t.Fatalf("content %q", got)
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "outside the volume" {
		t.Fatalf("the file outside the volume changed: %q, %v", b, err)
	}
	wantTmpEmpty(t, s)
}

func TestBadPathEverywhere(t *testing.T) {
	s := open(t)
	put(t, s, "ok/file", "x")
	nop := func(Info) error { return nil }
	for _, bad := range []string{"", "/abs", "a/../b", ".tmp/x", "a//b", `a\b`, "a\x00"} {
		calls := map[string]error{
			"Abs":        second(s.Abs(bad)),
			"Stat":       second(s.Stat(bad)),
			"Exists":     second(s.Exists(bad)),
			"SHA256Of":   second(s.SHA256Of(ctx, bad)),
			"Delete":     s.Delete(bad),
			"DeleteTree": s.DeleteTree(bad),
			"Write":      second(s.Write(ctx, bad, strings.NewReader("x"), Replace, WriteOptions{})),
		}
		if bad != "" { // "" is the whole volume for these two
			calls["Walk"] = s.Walk(bad, nop)
			_, _, err := s.TreeSize(bad)
			calls["TreeSize"] = err
		}
		_, _, err := s.OpenFile(bad)
		calls["OpenFile"] = err
		for name, err := range calls {
			if !errors.Is(err, ErrBadPath) {
				t.Errorf("%s(%q) = %v, want ErrBadPath", name, bad, err)
			}
		}
	}
	// Nothing was touched, and a bad Write does not even stage.
	wantTmpEmpty(t, s)
	if got := walkRels(t, s, ""); !reflect.DeepEqual(got, []string{"ok/file"}) {
		t.Fatalf("volume holds %v", got)
	}
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}
}

func second[T any](_ T, err error) error { return err }

func TestErrorsAreDistinct(t *testing.T) {
	all := []error{ErrNotFound, ErrExists, ErrBadPath, ErrDigestMismatch, ErrSizeMismatch}
	for i, a := range all {
		for j, b := range all {
			if (i == j) != errors.Is(a, b) {
				t.Errorf("errors.Is(%v, %v) = %v", a, b, errors.Is(a, b))
			}
		}
	}
}

// pattern is an endless, cheap, not constant byte stream. It makes its
// bytes on the fly and holds none of them.
type pattern struct{ pos uint64 }

func (p *pattern) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = byte(p.pos>>8) ^ byte(p.pos*31)
		p.pos++
	}
	return len(b), nil
}

func TestLargeBodyBoundedMemory(t *testing.T) {
	const size = 64 << 20
	s := open(t)

	// The expected digests, from a second run of the same generator.
	want256, want1 := sha256.New(), sha1.New()
	if _, err := io.Copy(io.MultiWriter(want256, want1), io.LimitReader(&pattern{}, size)); err != nil {
		t.Fatal(err)
	}

	var peak atomic.Uint64
	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	src := &countingReader{r: io.LimitReader(&pattern{}, size)}
	sampled := readerFunc(func(p []byte) (int, error) {
		if src.n%(8<<20) == 0 { // a sample every 8 MiB
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > peak.Load() {
				peak.Store(m.HeapAlloc)
			}
		}
		return src.Read(p)
	})

	rel := "docs/site/big.tar"
	info, err := s.Write(ctx, rel, sampled, CreateOnly,
		WriteOptions{Hashes: []Algorithm{SHA1}, MaxBytes: size, Size: size, SHA256: hex.EncodeToString(want256.Sum(nil))})
	if err != nil {
		t.Fatal(err)
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	if info.Size != size {
		t.Fatalf("Size = %d, want %d", info.Size, size)
	}
	if info.Sums[SHA256] != hex.EncodeToString(want256.Sum(nil)) || info.Sums[SHA1] != hex.EncodeToString(want1.Sum(nil)) {
		t.Fatalf("Sums = %v", info.Sums)
	}
	if st, err := s.Stat(rel); err != nil || st.Size != size {
		t.Fatalf("Stat = %+v, %v", st, err)
	}
	if got, err := s.SHA256Of(ctx, rel); err != nil || got != info.Sums[SHA256] {
		t.Fatalf("SHA256Of = %q, %v", got, err)
	}

	// Loose bounds: a copy that held the body would need 64 MiB or more.
	const bound = 8 << 20
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > bound {
		t.Fatalf("the write allocated %d bytes in total, want under %d", allocated, bound)
	}
	if p := peak.Load(); p > before.HeapAlloc+bound {
		t.Fatalf("heap grew from %d to %d during the write, want under %d more", before.HeapAlloc, p, bound)
	}
	wantTmpEmpty(t, s)

	// Free the volume space early: /tmp may be small.
	if err := s.Delete(rel); err != nil {
		t.Fatal(err)
	}
}

// An unsynced store (a test's volume, qits-4027) writes, commits and
// reads as the store does, on the same root; only the fsyncs are left out.
func TestUnsyncedStoreWritesAsTheStoreDoes(t *testing.T) {
	synced := open(t)
	s := synced.Unsynced()
	if s.Root() != synced.Root() || synced.unsynced || !s.unsynced {
		t.Fatalf("roots %q %q, unsynced %v %v", s.Root(), synced.Root(), synced.unsynced, s.unsynced)
	}
	put(t, s, "daemons/daemons/contract-daemon/2026.1.0", "contract-daemon 2026.1.0")
	if got := read(t, synced, "daemons/daemons/contract-daemon/2026.1.0"); got != "contract-daemon 2026.1.0" {
		t.Fatalf("read %q", got)
	}
	if _, err := s.Write(ctx, "daemons/daemons/contract-daemon/2026.1.0", strings.NewReader("again"), CreateOnly, WriteOptions{}); !errors.Is(err, ErrExists) {
		t.Fatalf("create-only twice: %v", err)
	}
	tree, err := s.StageTree()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tree.Write(ctx, "a/index.html", strings.NewReader("hello"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := tree.Commit("docs/site/1.0"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, synced, "docs/site/1.0/a/index.html"); got != "hello" {
		t.Fatalf("tree read %q", got)
	}
	if names := tmpNames(t, s); len(names) != 0 {
		t.Fatalf("left in .tmp: %v", names)
	}
}
