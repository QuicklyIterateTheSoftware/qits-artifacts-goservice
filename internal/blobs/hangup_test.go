package blobs

import (
	"bytes"
	"io"
	"net/http"
	"testing"
	"time"
)

// Clients that read a blob and close the connection at once (as curl
// does) still leave every copy stored (review S8).
func TestCopiesAreKeptWhenTheReaderHangsUp(t *testing.T) {
	java := &javaStore{blobs: map[string][]byte{}}
	var ids []string
	for i := range 10 {
		b := png(uint32(2+i), 2, 200000)
		ids = append(ids, sha(b))
		java.blobs[sha(b)] = b
	}
	env := start(t, java, nil)
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	for _, id := range ids {
		req, _ := http.NewRequest("GET", env.URL+base+"ci-baselines/blobs/"+id, nil)
		req.Header.Set("Authorization", "Bearer "+env.Idp.Agent(t))
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || !bytes.Equal(body, java.blobs[id]) {
			t.Fatalf("read: %v", err)
		}
	}
	path := func(id string) string { p, _ := pathOf("ci-baselines", id); return p }
	deadline := time.Now().Add(5 * time.Second)
	for _, id := range ids {
		for {
			if _, err := env.Deps.Files.Get(t.Context(), path(id)); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the blob %s the client read was not kept", id)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}
