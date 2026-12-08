package npm

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// secondProcess is the registry as a second process of a deploy runs it:
// its own view of the same volume, the same database. It is called without
// the gate (the first process has it), so the publisher is unknown.
func secondProcess(t testing.TB, env *testkit.Env) *registry {
	t.Helper()
	volume, err := blobfs.Open(env.Data)
	if err != nil {
		t.Fatal(err)
	}
	d := *env.Deps
	d.Volume = volume
	d.Files = &files.Files{Volume: volume, DB: env.Pool}
	return &registry{&d}
}

// putOn sends a PUT to either process.
func putOn(c *client, second *registry, useSecond bool, path, body string) (int, string) {
	if !useSecond {
		res, answer := c.do("PUT", path, c.ci, body)
		return res.StatusCode, answer
	}
	w := httptest.NewRecorder()
	second.ServeHTTP(w, httptest.NewRequest("PUT", path, strings.NewReader(body)))
	return w.Code, w.Body.String()
}

// Two processes publish one version at once, each with its own bytes:
// exactly one wins, the others get the 403, and what is served is the
// winner's tarball with the winner's hashes.
func TestTwoWritersOnOneVersion(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	second := secondProcess(t, c.env)
	for round := range 5 {
		name := fmt.Sprintf("@race/one-%d", round)
		const writers = 8
		docs := make([]publishDoc, writers)
		codes := make([]int, writers)
		bodies := make([]string, writers)
		var wg sync.WaitGroup
		for i := range writers {
			docs[i] = doc(name, "1.0.0").with([]byte(fmt.Sprintf("the bytes of writer %d in round %d", i%4, round))) // some writers share bytes
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[i], bodies[i] = putOn(c, second, i%2 == 1, Mount+"/npm/"+encoded(name), docs[i].String())
			}()
		}
		wg.Wait()
		winner := -1
		for i, code := range codes {
			switch {
			case code == 201 && winner == -1:
				winner = i
			case code == 201:
				t.Fatalf("round %d: two writers won (%d and %d)", round, winner, i)
			case code != 403 || !strings.Contains(bodies[i], "published versions are immutable"):
				t.Errorf("round %d: writer %d: %d %s", round, i, code, bodies[i])
			}
		}
		if winner == -1 {
			t.Fatalf("round %d: nobody won: %v %v", round, codes, bodies)
		}
		res, tarball := c.get("/npm/" + name + "/-/one-" + fmt.Sprint(round) + "-1.0.0.tgz")
		if res.StatusCode != 200 || tarball != string(docs[winner].tarball) {
			t.Errorf("round %d: the served tarball is not the winner's: %d %q", round, res.StatusCode, tarball)
		}
		p := c.packumentOf(name)
		if at(p, "versions", "1.0.0", "dist", "integrity").s != integrityOfBytes(docs[winner].tarball) ||
			res.Header.Get("X-Npm-Integrity") != integrityOfBytes(docs[winner].tarball) {
			t.Errorf("round %d: the hashes are not the winner's", round)
		}
	}
	assertNoTemp(t, c.env)
}

// Two processes publish different versions of one package at once, all onto
// latest. Whatever the order: latest names the highest version that was
// published, and a refused version left nothing behind.
func TestTwoWritersOnLatest(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	second := secondProcess(t, c.env)
	const name = "race-latest"
	const writers = 12
	codes := make([]int, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], _ = putOn(c, second, i%2 == 1, Mount+"/npm/"+name, doc(name, fmt.Sprintf("%d.0.0", i+1)).String())
		}()
	}
	wg.Wait()
	var published []string
	highest := 0
	for i, code := range codes {
		version := fmt.Sprintf("%d.0.0", i+1)
		file := filepath.Join(c.env.Data, "npm/npm", name, "-", name+"-"+version+".tgz")
		_, statErr := os.Stat(file)
		switch code {
		case 201:
			published = append(published, version)
			highest = i + 1
			if statErr != nil {
				t.Errorf("%s was published without its file: %v", version, statErr)
			}
		case 403: // latest had moved past it already
			if !os.IsNotExist(statErr) {
				t.Errorf("the refused %s left its file: %v", version, statErr)
			}
		default:
			t.Errorf("%s: %d", version, code)
		}
	}
	p := c.packumentOf(name)
	slices.Sort(published)
	if got := keysOf(at(p, "versions")); got != strings.Join(published, ",") {
		t.Errorf("versions %s, published %v", got, published)
	}
	if got := at(p, "dist-tags", "latest").s; got != fmt.Sprintf("%d.0.0", highest) {
		t.Errorf("latest is %s, the highest published is %d.0.0 (codes %v)", got, highest, codes)
	}
	assertNoTemp(t, c.env)
}

// A publish and a delete of the same version at once, from two processes:
// the end is either "published" or "deleted with a tombstone", never a row
// without its file.
func TestPublishAgainstDelete(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	second := secondProcess(t, c.env)
	const name = "race-delete"
	d := doc(name, "1.0.0").tagged("")
	for round := range 40 {
		c.mustPublishOrRestore(d)
		if _, err := DeleteDistTag(t.Context(), c.env.Deps, "npm", name, "latest"); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		var deleteErr error
		go func() { defer wg.Done(); deleteErr = Delete(t.Context(), second.d, "npm", name, "1.0.0") }()
		publishCode, publishBody := 0, ""
		go func() {
			defer wg.Done()
			res, body := c.publish(d) // 403 before the delete, 201 (a restore) after it
			publishCode, publishBody = res.StatusCode, body
		}()
		wg.Wait()
		if publishCode != 201 && publishCode != 403 {
			t.Errorf("round %d: the publish answered %d %s", round, publishCode, publishBody)
		}
		if deleteErr != nil {
			var tagged *TaggedError
			if !asTagged(deleteErr, &tagged) {
				t.Fatalf("round %d: Delete: %v", round, deleteErr)
			}
		}
		versions, err := Versions(t.Context(), c.env.Pool, "npm", name)
		if err != nil {
			t.Fatal(err)
		}
		res, _ := c.get("/npm/" + name + "/-/" + name + "-1.0.0.tgz")
		if (len(versions) == 1) != (res.StatusCode == http.StatusOK) || (res.StatusCode != 200 && res.StatusCode != 404) {
			t.Fatalf("round %d: %d rows, tarball %d", round, len(versions), res.StatusCode)
		}
	}
}

// A copy from the Java service and a publish of the same version at once:
// one version, one file, whoever was first.
func TestTwoCopiesOfOneJavaVersion(t *testing.T) {
	java := newJava(t)
	const name = "race-copy"
	d := doc(name, "1.0.0")
	java.publish(d)
	c := newClient(t, start(t, java, nil))
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, body := c.get("/npm/" + name + "/-/" + name + "-1.0.0.tgz")
			codes[i] = res.StatusCode
			if body != string(d.tarball) {
				t.Errorf("reader %d got other bytes (%d)", i, res.StatusCode)
			}
		}()
	}
	wg.Wait()
	v := waitForVersion(t, c.env, name, "1.0.0")
	if v.Source != "upstream" || v.SizeBytes != int64(len(d.tarball)) {
		t.Errorf("the copied version: %+v", v)
	}
	if all, _ := Versions(t.Context(), c.env.Pool, "npm", name); len(all) != 1 {
		t.Errorf("versions: %+v", all)
	}
	for i := 0; i < 100; i++ { // the last copies finish after their answers
		if entries, _ := os.ReadDir(filepath.Join(c.env.Data, ".tmp")); len(entries) == 0 {
			break
		}
		if i == 99 {
			t.Error("temp files stayed")
		}
		waitABit()
	}
}
