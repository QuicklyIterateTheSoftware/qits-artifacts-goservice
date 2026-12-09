package blobs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// javaListBytes caps the Java service's list answer. The list has no paging.
const javaListBytes = 64 << 20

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
		h.fail(w, "listing the records of "+repo.Name, err)
		return
	}
	union := d.Upstream.Enabled() && profileOf(repo.Type).maxBytes > 0
	var all []listed
	var java []recordJSON
	if union {
		// The one upstream call of the list route: the Java service's
		// records, plus what was uploaded here.
		java, err = javaRecords(upstream.Listing(ctx), d, upstream.CallerOf(r), repo.Name, f.meta)
		if upstream.Outage(err) {
			// The Java service failed: every record held here, alone.
			d.Log.Warn("blobs: the Java service failed; the list names this store only", "repository", repo.Name, "error", err)
			upstream.MarkLocalOnly(w)
			union, err = false, nil
		}
		if err != nil {
			upstream.WriteError(w, err)
			return
		}
	}
	if union {
		readHere, err := d.Queries().BlobsFileAccess(ctx, repo.Name)
		if err != nil {
			h.fail(w, "reading the access times of "+repo.Name, err)
			return
		}
		here := map[string]time.Time{}
		for _, row := range readHere {
			here[row.Sha256] = row.AccessedAt.Time
		}
		for _, rec := range java {
			l, err := javaListed(rec)
			if err != nil {
				upstream.WriteError(w, err)
				return
			}
			// A blob that was copied and read here: the newer access counts.
			if t, ok := here[l.json.ID]; ok && (l.accessed == nil || t.After(*l.accessed)) {
				l.accessed = &t
			}
			all = append(all, l)
		}
	}
	for _, rec := range local {
		if union && rec.Source != SourcePublish {
			continue // an imported record: the Java list has it
		}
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

// javaRecords reads the Java service's list of a repository. Only the
// meta. predicates go upstream: the other filters run here, after the
// local access times are known. A repository the Java service does not
// have is an empty list.
func javaRecords(ctx context.Context, d *app.Deps, who upstream.Caller, repository string, meta map[string]string) ([]recordJSON, error) {
	query := url.Values{}
	for key, value := range meta {
		query.Set("meta."+key, value)
	}
	path := "/artifacts/api/repositories/" + url.PathEscape(repository) + "/blobs"
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	var answer listJSON
	err := d.Upstream.GetJSON(ctx, who, path, javaListBytes, &answer)
	if errors.Is(err, upstream.ErrNotFound) {
		return nil, nil
	}
	return answer.Records, err
}

func javaListed(rec recordJSON) (listed, error) {
	l := listed{json: rec}
	l.json.AccessedAt = nil
	created, err := time.Parse(time.RFC3339Nano, rec.CreatedAt)
	if err != nil {
		return l, errors.Join(upstream.ErrBroken, err)
	}
	l.created = created
	if rec.AccessedAt != nil {
		accessed, err := time.Parse(time.RFC3339Nano, *rec.AccessedAt)
		if err != nil {
			return l, errors.Join(upstream.ErrBroken, err)
		}
		l.accessed = &accessed
	}
	return l, nil
}

// ImportRecords copies the Java service's records of a repository into
// blobs_record (source 'upstream') and returns how many were new. Run it
// for each ci-* repository before the Java service is switched off; running
// it again changes nothing. It copies no bytes: those come by copy-on-read.
func ImportRecords(ctx context.Context, d *app.Deps, who upstream.Caller, repository string) (int, error) {
	return importRecords(ctx, d, who, repository, "")
}

// importRecords is ImportRecords for the records of one blob (only), or
// for all of them when only is "".
func importRecords(ctx context.Context, d *app.Deps, who upstream.Caller, repository, only string) (int, error) {
	java, err := javaRecords(ctx, d, who, repository, nil)
	if err != nil {
		return 0, err
	}
	q := d.Queries()
	imported := 0
	for _, rec := range java {
		if only != "" && rec.ID != only {
			continue
		}
		l, err := javaListed(rec)
		if err != nil {
			return imported, err
		}
		if !blobID.MatchString(rec.ID) {
			return imported, errors.Join(upstream.ErrBroken, errors.New("a record's id is not a SHA-256: "+rec.ID))
		}
		if rec.Metadata == nil {
			rec.Metadata = map[string]string{}
		}
		raw, _ := json.Marshal(rec.Metadata)
		params := store.BlobsImportRecordParams{
			ID: newRowID(l.created), Repository: repository, BlobID: rec.ID, Mediatype: rec.MediaType,
			SizeBytes: rec.Size, CreatedAt: timestamp(l.created), Meta: raw,
		}
		if l.accessed != nil {
			params.AccessedAt = timestamp(*l.accessed)
		}
		n, err := q.BlobsImportRecord(ctx, params)
		if err != nil {
			return imported, err
		}
		imported += int(n)
	}
	return imported, nil
}
