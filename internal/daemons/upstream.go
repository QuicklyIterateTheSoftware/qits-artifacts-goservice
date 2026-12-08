package daemons

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// Everything in this file exists for the migration from the Java service.
// The daemon wire has no list route, so the lists come from the Java
// explorer API. To remove the migration: delete this file, Copy, keep and
// relay.

// listingCap bounds a Java explorer listing held in memory.
const listingCap = 8 << 20

// javaVersion is one entry of the Java explorer's version listing.
type javaVersion struct {
	Version     string  `json:"version"`
	Digest      string  `json:"digest"`
	SizeBytes   int64   `json:"sizeBytes"`
	PublishedAt string  `json:"publishedAt"`
	AccessedAt  *string `json:"accessedAt"`
}

func explorerPath(repository string) string {
	return "/artifacts/api/repositories/" + url.PathEscape(repository) + "/daemons"
}

// javaVersions reads the Java explorer's versions of one daemon, newest
// first. An unknown daemon is an empty list there. Errors come back as the
// upstream made them (ErrOff, ErrNotFound for the repository, ...).
func javaVersions(ctx context.Context, d *app.Deps, who upstream.Caller, repository, name string) ([]javaVersion, error) {
	var listing struct {
		Versions []javaVersion `json:"versions"`
	}
	err := d.Upstream.GetJSON(ctx, who, explorerPath(repository)+"/"+url.PathEscape(name)+"/versions", listingCap, &listing)
	return listing.Versions, err
}

// absent reports an answer that means "the Java service adds nothing": it
// is off, or it has no such repository.
func absent(err error) bool {
	return errors.Is(err, upstream.ErrOff) || errors.Is(err, upstream.ErrNotFound)
}

// NamesWithUpstream returns the daemon names of the repository, in byte
// order: the names stored here and the names the Java service lists, each
// once. With the upstream off it is Names. When the Java service does not
// answer it returns the upstream's error and no list: answer 502, never a
// 404 or a partial list.
func NamesWithUpstream(ctx context.Context, d *app.Deps, who upstream.Caller, repository string) ([]string, error) {
	names, err := Names(ctx, d.DB, repository)
	if err != nil || !d.Upstream.Enabled() {
		return names, err
	}
	var listing struct {
		Daemons []struct {
			Name string `json:"name"`
		} `json:"daemons"`
	}
	if err := d.Upstream.GetJSON(ctx, who, explorerPath(repository), listingCap, &listing); err != nil {
		if absent(err) {
			return names, nil
		}
		return nil, err
	}
	have := make(map[string]bool, len(names))
	for _, n := range names {
		have[n] = true
	}
	for _, j := range listing.Daemons {
		if !have[j.Name] {
			have[j.Name] = true
			names = append(names, j.Name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// VersionsWithUpstream returns the versions of one daemon, newest first:
// the versions stored here and the versions only the Java service lists. A
// version in both is shown once, from the local row. An entry that only the
// Java service holds has Source "upstream" and an empty Path: its bytes are
// not here (Copy fetches them). With the upstream off it is Versions. When
// the Java service does not answer it returns the upstream's error and no
// list: answer 502, never a 404 or a partial list.
func VersionsWithUpstream(ctx context.Context, d *app.Deps, who upstream.Caller, repository, name string) ([]Entry, error) {
	entries, err := Versions(ctx, d.DB, repository, name)
	if err != nil || !d.Upstream.Enabled() {
		return entries, err
	}
	listed, err := javaVersions(ctx, d, who, repository, name)
	if err != nil {
		if absent(err) {
			return entries, nil
		}
		return nil, err
	}
	have := make(map[string]bool, len(entries))
	for _, e := range entries {
		have[e.Version] = true
	}
	for _, j := range listed {
		if have[j.Version] {
			continue
		}
		have[j.Version] = true
		e := Entry{Repository: repository, Name: name, Version: j.Version, SizeBytes: j.SizeBytes, Source: files.SourceUpstream}
		if len(j.Digest) > len("sha256:") {
			e.SHA256 = j.Digest[len("sha256:"):]
		}
		if e.PublishedAt, err = time.Parse(time.RFC3339Nano, j.PublishedAt); err != nil {
			return nil, fmt.Errorf("daemons: %s %s: %w: publishedAt %q", name, j.Version, upstream.ErrBroken, j.PublishedAt)
		}
		if j.AccessedAt != nil {
			if t, err := time.Parse(time.RFC3339Nano, *j.AccessedAt); err == nil {
				e.AccessedAt = &t
			}
		}
		entries = append(entries, e)
	}
	// The order of the Java explorer and of Versions: newest first.
	sort.SliceStable(entries, func(i, k int) bool {
		if !entries[i].PublishedAt.Equal(entries[k].PublishedAt) {
			return entries[i].PublishedAt.After(entries[k].PublishedAt)
		}
		return entries[i].Version > entries[k].Version
	})
	return entries, nil
}
