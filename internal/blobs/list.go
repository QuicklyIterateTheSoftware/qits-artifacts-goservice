package blobs

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
)

// recordJSON is one record on the wire, in the Java service's key order.
type recordJSON struct {
	ID         string            `json:"id"`
	Repository string            `json:"repository"`
	MediaType  string            `json:"mediatype"`
	Size       int64             `json:"size"`
	CreatedAt  string            `json:"createdAt"`
	AccessedAt *string           `json:"accessedAt"`
	Metadata   map[string]string `json:"metadata"`
}

type listJSON struct {
	Records []recordJSON `json:"records"`
}

// filter is the parsed query of the list route (14.1.6).
type filter struct {
	meta                          map[string]string
	latest                        bool
	accessedAfter, accessedBefore *time.Time
	createdAfter, createdBefore   *time.Time
	minSize, maxSize              *int64
	neverAccessed                 *bool
}

// parseFilter reads the query. The second value is the sentence of the 400,
// or "".
func parseFilter(query url.Values) (filter, string) {
	f := filter{meta: map[string]string{}}
	for key, values := range query {
		value := ""
		if len(values) > 0 {
			value = values[0]
		}
		switch {
		case strings.HasPrefix(key, "meta."):
			f.meta[strings.TrimPrefix(key, "meta.")] = value
		case key == "latest":
			f.latest = strings.TrimSpace(value) == "" || strings.EqualFold(value, "true")
		}
	}
	var bad string
	instant := func(name string) *time.Time {
		value := query.Get(name)
		if strings.TrimSpace(value) == "" || bad != "" {
			return nil
		}
		t, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			bad = name + " must be an ISO-8601 instant"
			return nil
		}
		return &t
	}
	number := func(name string) *int64 {
		value := query.Get(name)
		if strings.TrimSpace(value) == "" || bad != "" {
			return nil
		}
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			bad = name + " must be an integer"
			return nil
		}
		return &n
	}
	f.accessedAfter, f.accessedBefore = instant("accessed-after"), instant("accessed-before")
	f.createdAfter, f.createdBefore = instant("created-after"), instant("created-before")
	f.minSize, f.maxSize = number("min-size"), number("max-size")
	if value := query.Get("never-accessed"); strings.TrimSpace(value) != "" && bad == "" {
		switch {
		case strings.EqualFold(value, "true"):
			yes := true
			f.neverAccessed = &yes
		case strings.EqualFold(value, "false"):
			no := false
			f.neverAccessed = &no
		default:
			bad = "never-accessed must be true or false"
		}
	}
	switch {
	case bad != "":
		return f, bad
	case f.minSize != nil && *f.minSize < 0 || f.maxSize != nil && *f.maxSize < 0:
		return f, "size bounds must be non-negative"
	case f.minSize != nil && f.maxSize != nil && *f.minSize > *f.maxSize:
		return f, "min-size must not exceed max-size"
	case f.accessedAfter != nil && f.accessedBefore != nil && f.accessedAfter.After(*f.accessedBefore):
		return f, "accessed-after must not exceed accessed-before"
	case f.createdAfter != nil && f.createdBefore != nil && f.createdAfter.After(*f.createdBefore):
		return f, "created-after must not exceed created-before"
	case f.neverAccessed != nil && *f.neverAccessed && (f.accessedAfter != nil || f.accessedBefore != nil):
		return f, "never-accessed=true cannot be combined with access bounds"
	}
	return f, ""
}

// listed is a record while the list is built.
type listed struct {
	json     recordJSON
	created  time.Time
	accessed *time.Time
	rowID    string
}

func (f filter) matches(l listed) bool {
	for key, want := range f.meta {
		if got, ok := l.json.Metadata[key]; !ok || got != want {
			return false
		}
	}
	// All bounds are inclusive. A record that was never read matches no
	// access bound.
	switch {
	case f.accessedAfter != nil && (l.accessed == nil || l.accessed.Before(*f.accessedAfter)),
		f.accessedBefore != nil && (l.accessed == nil || l.accessed.After(*f.accessedBefore)),
		f.createdAfter != nil && l.created.Before(*f.createdAfter),
		f.createdBefore != nil && l.created.After(*f.createdBefore),
		f.minSize != nil && l.json.Size < *f.minSize,
		f.maxSize != nil && l.json.Size > *f.maxSize,
		f.neverAccessed != nil && *f.neverAccessed != (l.accessed == nil):
		return false
	}
	return true
}

func localListed(rec Record) listed {
	l := listed{created: rec.CreatedAt, accessed: rec.AccessedAt, rowID: rec.rowID}
	l.json = recordJSON{ID: rec.BlobID, Repository: rec.Repository, MediaType: rec.MediaType, Size: rec.SizeBytes,
		CreatedAt: httpkit.Instant(rec.CreatedAt), Metadata: rec.Meta}
	return l
}

// list is GET /artifacts/api/repositories/{repo}/blobs: every matching
// record in one answer, newest first. It works on a repository of any type.
func (h *handlers) list(w http.ResponseWriter, r *http.Request) {
	d, ctx := h.d, r.Context()
	repo, ok := h.findRepository(w, r)
	if !ok {
		return
	}
	f, bad := parseFilter(r.URL.Query())
	if bad != "" {
		message(w, http.StatusBadRequest, bad)
		return
	}
	local, err := List(ctx, d.DB, repo.Name)
	if err != nil {
		h.fail(w, r, "listing the records of "+repo.Name, err)
		return
	}
	all := make([]listed, 0, len(local))
	for _, rec := range local {
		all = append(all, localListed(rec))
	}
	sort.SliceStable(all, func(i, j int) bool {
		if !all[i].created.Equal(all[j].created) {
			return all[i].created.After(all[j].created)
		}
		return all[i].rowID > all[j].rowID
	})
	out := listJSON{Records: []recordJSON{}}
	groups := map[[2]string]bool{}
	for _, l := range all {
		if !f.matches(l) {
			continue
		}
		if f.latest {
			// The newest record per branch and flow; a missing key counts as "".
			group := [2]string{l.json.Metadata["git.branch.name"], l.json.Metadata["qits.userflow.name"]}
			if groups[group] {
				continue
			}
			groups[group] = true
		}
		if l.accessed != nil {
			s := httpkit.Instant(*l.accessed)
			l.json.AccessedAt = &s
		}
		if l.json.Metadata == nil {
			l.json.Metadata = map[string]string{}
		}
		out.Records = append(out.Records, l.json)
	}
	writeJSON(w, http.StatusOK, out)
}
