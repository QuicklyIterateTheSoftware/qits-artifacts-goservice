package daemons

import (
	"io"
	"net/http"
	"testing"
)

// A client that reads the binary and closes the connection at once (as
// curl does) still leaves the copy stored (review S8).
func TestACopyIsKeptWhenTheReaderHangsUp(t *testing.T) {
	env := start(t, &java{}, nil)
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	req, _ := http.NewRequest("GET", env.URL+Mount+"/old/1.0", nil)
	req.Header.Set("Authorization", "Bearer "+env.Idp.Agent(t))
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || string(body) != javaBinary {
		t.Fatalf("read: %v %q", err, body)
	}
	if _, kept := waitFor(t, env, "old", "1.0"); !kept {
		t.Error("the binary the client read was not kept")
	}
}
