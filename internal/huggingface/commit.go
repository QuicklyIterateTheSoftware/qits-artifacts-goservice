package huggingface

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/fill"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

const (
	// fetchTimeout bounds one question to the upstream. With a stored answer
	// to fall back on it is shorter: the client waits 10 s.
	fetchTimeout = 30 * time.Second
	renewTimeout = 6 * time.Second
	// storeTimeout bounds the database work of one answer.
	storeTimeout = time.Minute

	infoName = "info"
	// maxName is the limit of a document's name, a key in the database.
	maxName = 2048
)

// commit is one commit of a model.
type commit struct{ repository, model, id string }

func (h *handler) now() pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: h.d.Clock(), Valid: true}
}

// load runs fn. Requests with one key at the same time share the work and
// the result. It goes on when a client leaves.
func load[T any](ctx context.Context, h *handler, key string, fn func(ctx context.Context) (T, fill.Origin, error)) (T, fill.Origin, error) {
	type result struct {
		value  T
		origin fill.Origin
	}
	started := false
	done := h.loads.DoChan(key, func() (any, error) {
		started = true
		ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout+storeTimeout)
		defer cancel()
		value, origin, err := fn(ctx)
		return result{value, origin}, err
	})
	select {
	case <-ctx.Done():
		var none T
		return none, "", ctx.Err()
	case res := <-done:
		out := res.Val.(result)
		if !started && out.origin == fill.Fill {
			out.origin = fill.Join
		}
		return out.value, out.origin, res.Err
	}
}

// commitOf is the commit of a revision. A commit is its own; whether it
// exists shows with what is asked of it.
func (h *handler) commitOf(ctx context.Context, repository, model, revision string) (commit, fill.Origin, error) {
	if commitID.MatchString(revision) {
		return commit{repository, model, revision}, fill.Hit, nil
	}
	return load(ctx, h, "ref "+repository+"/"+model+"/"+revision, func(ctx context.Context) (commit, fill.Origin, error) {
		cached, err := h.d.Queries().HfGetRef(ctx, store.HfGetRefParams{Repository: repository, Model: model, Revision: revision})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return commit{}, "", err
		}
		isCached, timeout := err == nil, fetchTimeout
		if isCached {
			timeout = renewTimeout
			if h.d.Clock().Sub(cached.FetchedAt.Time) <= h.d.Config.Mirror.HuggingFaceRefTTL {
				return commit{repository, model, cached.CommitID}, fill.Hit, nil
			}
		}
		doc, sha, err := h.download(ctx, model+"/revision/"+url.PathEscape(revision), timeout)
		if err == nil && !commitID.MatchString(sha) {
			err = fmt.Errorf("huggingface: the upstream names no commit of %s: %q", revision, sha)
		}
		var no *refused
		if err != nil && isCached && !errors.As(err, &no) {
			h.d.Log.Warn("huggingface: a revision could not be renewed; the stored commit is served",
				"repository", repository, "model", model, "revision", revision, "error", err)
			return commit{repository, model, cached.CommitID}, stale, nil
		}
		if err != nil {
			return commit{}, "", err
		}
		c := commit{repository, model, sha}
		return c, fill.Fill, h.save(ctx, c, func(q *store.Queries) error {
			if err := saveDocument(ctx, q, c, infoName, doc); err != nil {
				return err
			}
			return q.HfUpsertRef(ctx, store.HfUpsertRefParams{
				Repository: repository, Model: model, Revision: revision, CommitID: sha, FetchedAt: h.now(),
			})
		})
	})
}

// save writes rows that belong to c, in one transaction with c itself.
func (h *handler) save(ctx context.Context, c commit, rows func(q *store.Queries) error) error {
	tx, err := h.d.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := store.New(tx)
	if err := q.HfUpsertCommit(ctx, store.HfUpsertCommitParams{
		Repository: c.repository, Model: c.model, CommitID: c.id, AccessedAt: h.now(),
	}); err != nil {
		return err
	}
	if err := rows(q); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func saveDocument(ctx context.Context, q *store.Queries, c commit, name string, doc document) error {
	return q.HfUpsertDocument(ctx, store.HfUpsertDocumentParams{
		Repository: c.repository, Model: c.model, CommitID: c.id, Name: name, Body: doc.body, NextQuery: doc.next,
	})
}

func (h *handler) info(w http.ResponseWriter, r *http.Request, repository, model, revision string) error {
	if err := h.check(r.Context(), repository, model, revision, ""); err != nil {
		return err
	}
	c, origin, err := h.commitOf(r.Context(), repository, model, revision)
	if err != nil {
		return err
	}
	return h.document(w, r, c, origin, infoName, "/revision/"+c.id)
}

func (h *handler) tree(w http.ResponseWriter, r *http.Request, repository, model, revision, path string) error {
	if err := h.check(r.Context(), repository, model, revision, path); err != nil {
		return err
	}
	query, err := pageQuery(r.URL.Query())
	if err != nil {
		return err
	}
	name := "tree/" + path + "?" + query
	if len(name) > maxName {
		return errBadQuery
	}
	c, origin, err := h.commitOf(r.Context(), repository, model, revision)
	if err != nil {
		return err
	}
	below := "/tree/" + c.id
	if path != "" {
		below += "/" + escape(path)
	}
	return h.document(w, r, c, origin, name, below+"?"+query)
}

// document answers with an API document about c. below is where the upstream
// has it, after the name of the model.
func (h *handler) document(w http.ResponseWriter, r *http.Request, c commit, revision fill.Origin, name, below string) error {
	doc, origin, err := load(r.Context(), h, "doc "+c.repository+"/"+c.model+"@"+c.id+" "+name, func(ctx context.Context) (document, fill.Origin, error) {
		row, err := h.d.Queries().HfGetDocument(ctx, store.HfGetDocumentParams{
			Repository: c.repository, Model: c.model, CommitID: c.id, Name: name,
		})
		if err == nil {
			return document{row.Body, row.NextQuery}, fill.Hit, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return document{}, "", err
		}
		doc, sha, err := h.download(ctx, c.model+below, fetchTimeout)
		if err != nil {
			return document{}, "", err
		}
		if name == infoName && sha != c.id {
			return document{}, "", fmt.Errorf("huggingface: the upstream answered with commit %q for %s", sha, c.id)
		}
		return doc, fill.Fill, h.save(ctx, c, func(q *store.Queries) error { return saveDocument(ctx, q, c, name, doc) })
	})
	if err != nil {
		return err
	}
	unzip, err := gzip.NewReader(bytes.NewReader(doc.body))
	if err != nil {
		return err
	}
	h.answered(r, c, first(revision, origin))
	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("Cache-Control", "no-cache")
	header.Set("X-Repo-Commit", c.id)
	if doc.next != nil {
		path, _, _ := strings.Cut(below, "?")
		// Absolute: huggingface_hub asks for it as it is. The node mirror puts
		// its own address in the place of this one.
		scheme := "http"
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		header.Set("Link", "<"+scheme+"://"+ingress.Authority(r.Host)+Mount+"/"+c.repository+"/api/models/"+c.model+path+"?"+*doc.next+`>; rel="next"`)
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return nil
	}
	if _, err := io.Copy(w, unzip); err != nil {
		h.d.LogFailure(r, "huggingface: a document was cut", err)
		// The status is out. Cut the connection, or half a document looks whole.
		panic(http.ErrAbortHandler)
	}
	return nil
}
