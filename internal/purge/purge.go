// Package purge is the application purge:
// POST /artifacts/api/applications/{application}/purge (java-surface.md, 17.5).
//
// qits-deployments calls it when an application is decommissioned. It
// removes what the application's repositories published, from five
// families: docs, maven, npm, oci, sbom. It asks no pin, no retention rule
// and no keep closure: a decommission is an explicit decision. One keep
// stands above it (qits-3832): a version that a repository's main, a release
// not yet on main, or a deployed or rollback release still pins (the
// maintenance dependency pins) stays, and the log says so. When those pins
// cannot be read the purge answers 503 and removes nothing.
//
// # What matches
//
// Two steps, as in the Java service (rules.go, families.go):
//
//  1. A name makes a package a candidate. The rules are equalities on the
//     naming conventions, never a prefix match.
//  2. The recorded publisher decides each version. A version goes only when
//     the repository that released it (release_origin; for docs the
//     version's own git.repository.name metadata first) is one the request
//     names. A version with no recorded publisher stays, with a WARN line.
//     A request that names no repository removes nothing.
//
// Do not widen these rules. A package name is not owned by one repository,
// and a purge cannot be undone.
//
// Not touched: daemon binaries, Go modules and their SBOMs, CI records,
// release origins, npm tombstones.
//
// # Differences from the Java service
//
//   - The files go with the rows. The Java purge deleted rows only and its
//     blob sweep never took the bytes, so they stayed for ever (a defect).
//     Here every delete goes through the family's Go API, which removes a
//     file with its row.
//   - One purge or GC sweep runs at a time (engine.SweepLock). A call waits
//     up to 45 s for the lock, then answers 503 with Retry-After.
//   - A package is not removed in one transaction: each version (maven,
//     npm, docs, sbom) or each image (oci) is. A failure answers 500 with
//     the earlier versions gone; the next call removes the rest. A caller
//     who hangs up does not stop a purge that has begun.
//   - OCI goes through oci.Collect with the GC grace period. A manifest
//     pushed within the grace period stays (its tags still go); the GC
//     takes it later as an untagged manifest.
package purge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
)

// The wait for the sweep lock. The caller (qits-deployments) gives up after
// 60 s, so the wait ends before that.
const (
	lockWait  = 45 * time.Second
	lockEvery = 250 * time.Millisecond
	// retryAfter is the Retry-After of the 503, in seconds.
	retryAfter = 30
	// purgeTimeout bounds a purge that has begun, whether its caller waits or
	// not. It is far above a purge that works: only a hung one ends by it.
	purgeTimeout = 10 * time.Minute
	// maxBody is the cap of the request body. A real body is a short list
	// of repository names.
	maxBody = 1 << 20
)

// namePattern is the one spelling an application or repository name may
// have: lower case, digits and dashes. It is in the 400 message.
const namePattern = "[a-z0-9][a-z0-9-]*"

var nameRE = regexp.MustCompile("^" + namePattern + "$")

// Report is the answer: what went.
type Report struct {
	Application string    `json:"application"`
	Removed     []Package `json:"removed"`
}

// Package is one package that lost versions.
type Package struct {
	// Type is docs, maven, npm, oci or sbom.
	Type       string `json:"type"`
	Repository string `json:"repository"`
	// Name is the docs site, groupId:artifactId, the npm package, the image
	// without its repository, or <packageType>/<packageName> of an SBOM.
	Name string `json:"name"`
	// Versions are the versions removed, sorted. For oci: the tags and the
	// manifests (sha256:<hex>) in one list.
	Versions []string `json:"versions"`
}

// service is the purge of one running service.
type service struct {
	// fixed is set by FamilyWith; nil reads the environment.
	fixed *settings.Settings
	wait  time.Duration
	every time.Duration

	once     sync.Once
	settings settings.Settings
	err      error
}

// load reads the GC settings once. Register and Start both call it.
func (s *service) load(d *app.Deps) (settings.Settings, error) {
	s.once.Do(func() {
		if s.fixed != nil {
			s.settings = *s.fixed
			return
		}
		s.settings, s.err = settings.FromEnv(d.Config.Domain, d.Config.GoModulePrefix())
	})
	return s.settings, s.err
}

// overrides holds what a contract state changed in the settings of one
// service instance (*app.Deps -> func(*settings.Settings)).
var overrides sync.Map

// Configure changes the settings the purge of one service instance runs
// with, on top of its own. Only the set-up of a contract state calls it
// (contractstates.go): the binary never does.
func Configure(d *app.Deps, change func(*settings.Settings)) {
	overrides.Store(d, change)
}

// current is the settings of one purge: load's, with the instance's override.
func (s *service) current(d *app.Deps) (settings.Settings, error) {
	set, err := s.load(d)
	if err != nil {
		return set, err
	}
	if change, ok := overrides.Load(d); ok {
		change.(func(*settings.Settings))(&set)
	}
	return set, nil
}

// Family is this package's entry in internal/families. It reads the GC
// settings from the environment; a bad setting stops the start.
func Family() app.Family { return family(&service{wait: lockWait, every: lockEvery}) }

// FamilyWith is Family with the given GC settings, for tests.
func FamilyWith(s settings.Settings) app.Family {
	return family(&service{fixed: &s, wait: lockWait, every: lockEvery})
}

func family(s *service) app.Family {
	return app.Family{
		Name:     "purge",
		Register: func(mux app.Mux, d *app.Deps) { s.register(mux, d) },
		Start: func(_ context.Context, d *app.Deps) error {
			_, err := s.load(d)
			return err
		},
	}
}

func (s *service) register(mux app.Mux, d *app.Deps) {
	mux.Handle("POST /artifacts/api/applications/{application}/purge", d.Roles(app.RoleSystem)(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, d) })))
}

func (s *service) serve(w http.ResponseWriter, r *http.Request, d *app.Deps) {
	ctx := r.Context()
	set, err := s.current(d)
	if err != nil {
		// Start refuses such a service, so this is not reached in a running one.
		d.Fail(w, r, "reading the gc settings for a purge", err)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			httpkit.WriteTooLarge(w, maxBody)
			return
		}
		message(w, http.StatusBadRequest, bodyRefusal+err.Error())
		return
	}
	// The order of the checks is the Java service's: the body, then the
	// application, then each repository. Nothing is removed before all pass.
	repositories, why := repositoriesIn(raw)
	if why != "" {
		message(w, http.StatusBadRequest, bodyRefusal+why)
		return
	}
	application := r.PathValue("application")
	if !nameRE.MatchString(application) {
		message(w, http.StatusBadRequest, nameRefusal("application", application))
		return
	}
	named := map[string]bool{}
	for _, repository := range repositories {
		if !nameRE.MatchString(repository) {
			message(w, http.StatusBadRequest, nameRefusal("repository", repository))
			return
		}
		named[repository] = true
	}
	report := Report{Application: application, Removed: []Package{}}
	if len(named) == 0 {
		// Only a named repository's records attribute a version, so there
		// is nothing to judge.
		d.Log.Info("application purge of " + application + " names no repository: nothing is removed")
		writeJSON(w, http.StatusOK, report)
		return
	}

	// What still builds against a version keeps it (qits-3832): the purge
	// of qits-idp took @qits/idp-golden-masters 2026.1209.123506 while
	// qits-landing-app's main pinned it, and the next release could not
	// build. A package name is shared by an application's successive
	// repositories, and a decommission decides about the repository, never
	// about its consumers. Read before the lock, so the wait for it does not
	// grow by the read; an unanswered source removes nothing.
	pinned := pins.NewReader(d, set).ReadDependencies(ctx)
	if !pinned.Complete() {
		d.Log.Warn("application purge of "+application+" did not start: the dependency pins are unanswered",
			"why", pinned.WhyIncomplete())
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		message(w, http.StatusServiceUnavailable,
			"the dependency pins could not be read, so nothing of "+application+" was removed: "+pinned.WhyIncomplete())
		return
	}

	release, ok, err := s.lock(ctx, d)
	if err != nil {
		d.Fail(w, r, "taking the sweep lock for a purge", err)
		return
	}
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		message(w, http.StatusServiceUnavailable,
			"a garbage collection sweep or another purge is running; the purge of "+application+" did not start, try again later")
		return
	}
	defer release()

	p := &run{d: d, targets: newTargets(application, named), grace: set.Grace, pins: pinned}
	// Once begun, a purge runs on when the caller hangs up (qits-4800). A
	// second call does not find all that one cut short leaves: the files of a
	// maven artifact whose versions are gone, the manifests of an image whose
	// tags are.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), purgeTimeout)
	defer cancel()
	if err := p.all(ctx); err != nil {
		// What went before the failure stays gone; the next call takes the rest.
		d.Log.Error("application purge of "+application+" failed part way", "error", err, "removed", len(p.removed))
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	sort.SliceStable(p.removed, func(i, j int) bool {
		a, b := p.removed[i], p.removed[j]
		if a.Type != b.Type {
			return a.Type < b.Type
		}
		if a.Repository != b.Repository {
			return a.Repository < b.Repository
		}
		return a.Name < b.Name
	})
	report.Removed = append(report.Removed, p.removed...)
	writeJSON(w, http.StatusOK, report)
}

// writeJSON writes v as it is: "<" and "…" stay as they are in the 400
// messages, where encoding/json would write "\u003c" by default.
func writeJSON(w http.ResponseWriter, status int, v any) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	raw := bytes.TrimSuffix(out.Bytes(), []byte("\n"))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// message writes the API's error body: {"message": "<text>"}.
func message(w http.ResponseWriter, status int, text string) {
	writeJSON(w, status, map[string]string{"message": text})
}

// lock takes the lock a GC sweep also holds. app.Lock does not wait, so
// this tries again until the wait is over. ok is false when another sweep
// or purge held the lock the whole time.
func (s *service) lock(ctx context.Context, d *app.Deps) (release func(), ok bool, err error) {
	pool, isPool := d.DB.(app.Acquirer)
	if !isPool {
		return nil, false, errors.New("purge: the database cannot hand out a connection for the sweep lock")
	}
	deadline := time.Now().Add(s.wait)
	for {
		release, ok, err = app.Lock(ctx, pool, engine.SweepLock)
		if err != nil || ok {
			return release, ok, err
		}
		if !time.Now().Add(s.every).Before(deadline) {
			return nil, false, nil
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(s.every):
		}
	}
}

// bodyRefusal starts every 400 about the body. The "…" is U+2026.
const bodyRefusal = "the purge request body must be {\"repositories\":[\"<repository>\",…]} or absent: "

func nameRefusal(what, value string) string {
	return "the " + what + " to purge must match " + namePattern + ", got '" + value + "'"
}

// repositoriesIn reads the optional body {"repositories": [...]}. The body
// is taken as raw text: no Content-Type is needed. A blank body, an object
// without the key and a null value all name no repository. why is the tail
// of the 400 message, or "".
func repositoriesIn(raw []byte) (names []string, why string) {
	if strings.TrimSpace(string(raw)) == "" {
		return nil, ""
	}
	var document any
	if err := json.Unmarshal(raw, &document); err != nil {
		return nil, err.Error()
	}
	object, isObject := document.(map[string]any)
	if !isObject {
		return nil, "not an object"
	}
	value, present := object["repositories"]
	if !present || value == nil {
		return nil, ""
	}
	list, isList := value.([]any)
	if !isList {
		return nil, "repositories is not an array"
	}
	for _, element := range list {
		name, isString := element.(string)
		if !isString {
			return nil, "every repository must be a string"
		}
		names = append(names, name)
	}
	return names, ""
}
