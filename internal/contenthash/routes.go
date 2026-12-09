package contenthash

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// The path grammar of the Java service (ContentHashPaths), matched on the
// path as the client sent it. "@", ":" and "/" inside a name may be literal
// or percent-encoded; the "/-/" before the version is literal only. The 128
// bound of a segment counts decoded characters.
const (
	at      = `(?:@|%40)`
	colon   = `(?::|%3[aA])`
	slash   = `(?:/|%2[fF])`
	segment = `(?:` + at + `?[A-Za-z0-9](?:[A-Za-z0-9._~-]|` + colon + `){0,127})`
)

var versioned = regexp.MustCompile(`^` + Mount + `/(maven|npm|go)/(` + segment + `(?:` + slash + segment + `){0,3})/-/([A-Za-z0-9][A-Za-z0-9._+-]{0,127})$`)

const internalError = "internal content-hash store error"

type handler struct{ d *app.Deps }

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	m := versioned.FindStringSubmatch(path)
	if m == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		httpkit.Text(w, http.StatusNotFound, "not a route this content-hash surface serves: "+path)
		return
	}
	name, err := url.PathUnescape(m[2])
	if err != nil {
		httpkit.Text(w, http.StatusNotFound, "not a route this content-hash surface serves: "+path)
		return
	}
	h.serve(w, r, m[1], name, m[3])
}

// answer is the 200 body. The key order is the Java service's; contentHash
// is always there, null when the version has no hash.
type answer struct {
	Ecosystem   string  `json:"ecosystem"`
	Name        string  `json:"name"`
	Version     string  `json:"version"`
	ContentHash *string `json:"contentHash"`
}

func (h *handler) serve(w http.ResponseWriter, r *http.Request, ecosystem, name, requested string) {
	if ecosystem == Maven && !mavenName(name) {
		httpkit.Text(w, http.StatusNotFound, "not a maven groupId:artifactId: "+name)
		return
	}
	// A HEAD asks only whether the version exists; a GET needs its hash too.
	version, hash, found, err := h.resolve(w, r.Context(), upstream.CallerOf(r), ecosystem, name, requested, r.Method == http.MethodGet)
	switch {
	case upstream.Outage(err):
		// Never a 404: a client reads 404 as "not published, publish now".
		h.d.Log.Warn("content-hash read: the Java service did not answer", "ecosystem", ecosystem, "name", name, "version", requested, "error", err)
		httpkit.Text(w, http.StatusBadGateway, "the Java artifact service did not answer, and this store cannot answer alone for "+ecosystem+" "+name+"@"+requested)
		return
	case err != nil:
		// Never a 404: a client reads 404 as "not published, publish now".
		h.d.Log.Error("content-hash read failed", "ecosystem", ecosystem, "name", name, "version", requested, "error", err)
		httpkit.Text(w, http.StatusInternalServerError, internalError)
		return
	case !found && requested == Newest:
		httpkit.Text(w, http.StatusNotFound, "no version of "+ecosystem+" "+name+" is published")
		return
	case !found:
		httpkit.Text(w, http.StatusNotFound, "no such version: "+ecosystem+" "+name+"@"+requested)
		return
	}
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(answer{Ecosystem: ecosystem, Name: name, Version: version, ContentHash: hash}); err != nil {
		httpkit.Text(w, http.StatusInternalServerError, internalError)
		return
	}
	raw := bytes.TrimSuffix(body.Bytes(), []byte("\n"))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	// The answer moves when a newer version lands; a cached "unchanged" is a
	// publish skipped.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(raw)
	}
}

// mavenName is the Java rule for groupId:artifactId: exactly one colon, not
// first and not last, and no slash.
func mavenName(name string) bool {
	i := strings.IndexByte(name, ':')
	return i > 0 && i < len(name)-1 && strings.IndexByte(name[i+1:], ':') < 0 && !strings.Contains(name, "/")
}

var warned sync.Map // ecosystem -> logged once that it has no registry

// resolve finds the version the request names (requested, or the newest)
// and its hash. found is false when no such version is published, here or
// in the Java service.
//
// When the Java service fails (upstream.Outage), a version held here is
// still found: newest is the newest here. Only a hash that this ledger
// lacks and the caller needs (needHash) stays an error. Such an answer is
// marked on w (upstream.MarkLocalOnly).
func (h *handler) resolve(w http.ResponseWriter, ctx context.Context, who upstream.Caller, ecosystem, name, requested string, needHash bool) (version string, hash *string, found bool, err error) {
	d := h.d
	listing := upstream.Listing(ctx)
	reg := registryOf(ecosystem)
	if reg == nil {
		if _, logged := warned.LoadOrStore(ecosystem, true); !logged {
			d.Log.Error("content hashes: no registry is provided for the ecosystem; reads are answered by the Java service only, or fail when the upstream is off", "ecosystem", ecosystem)
		}
		if !d.Upstream.Enabled() {
			return "", nil, false, errNoRegistry(ecosystem)
		}
		got, err := askJava(listing, d, who, ecosystem, name, requested)
		if err != nil || got == nil {
			return "", nil, false, err
		}
		hash, err := h.settle(ctx, ecosystem, name, got)
		return got.Version, hash, err == nil, err
	}

	// java is what the Java service said about `version`, when it was asked.
	var java *javaAnswer
	if requested == Newest {
		versions, err := reg.Versions(ctx, d, name)
		if err != nil {
			return "", nil, false, err
		}
		for _, v := range versions {
			if !found || reg.Less(version, v) {
				version, found = v, true
			}
		}
		theirs, err := askJava(listing, d, who, ecosystem, name, Newest)
		if found && upstream.Outage(err) {
			d.Log.Warn("content hashes: the Java service failed; newest is the newest of this store", "ecosystem", ecosystem, "name", name, "error", err)
			upstream.MarkLocalOnly(w)
			theirs, err = nil, nil
		}
		if err != nil {
			return "", nil, false, err
		}
		if theirs != nil && (!found || reg.Less(version, theirs.Version)) {
			version, found, java = theirs.Version, true, theirs
		} else if theirs != nil && theirs.Version == version {
			java = theirs
		}
		if !found {
			return "", nil, false, nil
		}
	} else {
		has, err := reg.Has(ctx, d, name, requested)
		if err != nil {
			return "", nil, false, err
		}
		if !has {
			// Not stored here: the version may live only in the Java store.
			java, err = askJava(listing, d, who, ecosystem, name, requested)
			if err != nil || java == nil {
				return "", nil, false, err
			}
		}
		version = requested
	}

	stored, ok, err := Lookup(ctx, d.DB, RepositoryOf(ecosystem), ecosystem, name, version)
	if err != nil {
		return "", nil, false, err
	}
	if ok {
		return version, &stored, true, nil
	}
	// No row here. A version copied from the Java service has its hash only
	// in the Java ledger: ask for it, once.
	if java == nil {
		java, err = askJava(listing, d, who, ecosystem, name, version)
		if !needHash && upstream.Outage(err) {
			upstream.MarkLocalOnly(w)
			return version, nil, true, nil
		}
		if err != nil {
			return "", nil, false, err
		}
	}
	if java == nil {
		return version, nil, true, nil
	}
	java.Version = version
	hash, err = h.settle(ctx, ecosystem, name, java)
	return version, hash, err == nil, err
}

// settle copies the Java service's hash into this ledger and returns the
// hash to answer: this ledger's row when there is one, else what Java said.
func (h *handler) settle(ctx context.Context, ecosystem, name string, got *javaAnswer) (*string, error) {
	if err := adopt(ctx, h.d.DB, ecosystem, name, got); err != nil {
		return nil, err
	}
	stored, ok, err := Lookup(ctx, h.d.DB, RepositoryOf(ecosystem), ecosystem, name, got.Version)
	if err != nil {
		return nil, err
	}
	if ok {
		return &stored, nil
	}
	return got.ContentHash, nil
}

type errNoRegistry string

func (e errNoRegistry) Error() string {
	return "contenthash: no registry is provided for " + string(e) + " and the upstream is off: cannot tell which versions exist"
}
