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
//     names, and of the project the request names. A repository name is
//     unique within its project only, so the name alone would take another
//     project's versions (qits-5116). For docs the project is the metadata's
//     qits.project.slug, or else that of the release_origin row, when the row
//     names the same repository. A publisher that was renamed goes by its
//     present name, also in the metadata (qits-5162): its old name may be
//     another repository's. A version with no recorded publisher, or
//     with a named one whose project is not recorded, stays, with a WARN
//     line. A request that names no repository removes nothing; one that
//     names no project is refused.
//
// Do not widen these rules. A package name is not owned by one repository,
// and a purge cannot be undone.
//
// Not touched: daemon binaries, Go modules and their SBOMs, CI records,
// release origins, npm tombstones.
//
// # Differences from the Java service
//
//   - The body names the project, and it is required (qits-5116). The Java
//     purge took no project and an absent body.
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

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apigen"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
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
	// maxBody is the cap of the request body. A real body is a project and a
	// short list of repository names.
	maxBody = 1 << 20
)

// namePattern is the one spelling an application, project or repository name may
// have: lower case, digits and dashes. It is in the 400 message.
const namePattern = "[a-z0-9][a-z0-9-]*"

var nameRE = regexp.MustCompile("^" + namePattern + "$")

// Report is the answer: what went.
type Report = apigen.ApplicationPurgeReport

// Package is one package that lost versions.
type Package = apigen.PurgedPackage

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
	gate := apicall.Roles(d.Roles, map[apicall.Operation][]string{apigen.OpPurgeApplication: {app.RoleSystem}})
	apigen.RegisterApplicationPurgeController(mux, purges{s, d}, gate, d.Failed,
		apicall.Options{NoNewline: true, PlainHTML: true, ContentLength: true})
}

type purges struct {
	s *service
	d *app.Deps
}

func (p purges) PurgeApplication(ctx context.Context, call apigen.PurgeApplicationCall) (none apigen.PurgeApplicationAnswer, _ error) {
	s, d := p.s, p.d
	refused := func(why string) (apigen.PurgeApplicationAnswer, error) {
		return apigen.PurgeApplication400(apigen.Message{Message: why}), nil
	}
	busy := func(why string) (apigen.PurgeApplicationAnswer, error) {
		return apigen.PurgeApplication503(apigen.Message{Message: why}).With("Retry-After", strconv.Itoa(retryAfter)), nil
	}
	set, err := s.current(d)
	if err != nil {
		// Start refuses such a service, so this is not reached in a running one.
		return none, &app.Failure{What: "reading the gc settings for a purge", Err: err}
	}
	raw, err := call.Body(maxBody)
	// io.EOF: no body, or a blank one. requestIn refuses it with the others.
	if err != nil && !errors.Is(err, io.EOF) {
		if errors.As(err, new(*http.MaxBytesError)) {
			return apigen.PurgeApplication413(apigen.Message{Message: httpkit.CapMessage(maxBody)}).With("Connection", "close"), nil
		}
		return refused(bodyRefusal + err.Error())
	}
	// The order of the checks is the Java service's: the body, then the
	// application, then each repository; the project, which that service did
	// not know, comes before the repositories. Nothing is removed before all pass.
	asked, why := requestIn(raw)
	if why != "" {
		return refused(bodyRefusal + why)
	}
	application := call.Application()
	if !nameRE.MatchString(application) {
		return refused(nameRefusal("application", application))
	}
	if !nameRE.MatchString(asked.project) {
		return refused(nameRefusal("project", asked.project))
	}
	named := map[string]bool{}
	for _, repository := range asked.repositories {
		if !nameRE.MatchString(repository) {
			return refused(nameRefusal("repository", repository))
		}
		named[repository] = true
	}
	report := Report{Application: application, Removed: []Package{}}
	if len(named) == 0 {
		// Only a named repository's records attribute a version, so there
		// is nothing to judge.
		d.Log.Info("application purge of " + application + " names no repository: nothing is removed")
		return apigen.PurgeApplication200(report), nil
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
		return busy("the dependency pins could not be read, so nothing of " + application + " was removed: " + pinned.WhyIncomplete())
	}

	release, ok, err := s.lock(ctx, d)
	if err != nil {
		return none, &app.Failure{What: "taking the sweep lock for a purge", Err: err}
	}
	if !ok {
		return busy("a garbage collection sweep or another purge is running; the purge of " + application + " did not start, try again later")
	}
	defer release()

	job := &run{d: d, targets: newTargets(application, asked.project, named), grace: set.Grace, pins: pinned}
	// Once begun, a purge runs on when the caller hangs up (qits-4800). A
	// second call does not find all that one cut short leaves: the files of a
	// maven artifact whose versions are gone, the manifests of an image whose
	// tags are.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), purgeTimeout)
	defer cancel()
	if err := job.all(ctx); err != nil {
		// What went before the failure stays gone; the next call takes the rest.
		d.Log.Error("application purge of "+application+" failed part way", "error", err, "removed", len(job.removed))
		return none, app.ErrLogged
	}
	sort.SliceStable(job.removed, func(i, j int) bool {
		a, b := job.removed[i], job.removed[j]
		if a.Type != b.Type {
			return a.Type < b.Type
		}
		if a.Repository != b.Repository {
			return a.Repository < b.Repository
		}
		return a.Name < b.Name
	})
	report.Removed = append(report.Removed, job.removed...)
	return apigen.PurgeApplication200(report), nil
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
const bodyRefusal = "the purge request body must be {\"project\":\"<slug>\",\"repositories\":[\"<repository>\",…]}: "

func nameRefusal(what, value string) string {
	return "the " + what + " to purge must match " + namePattern + ", got '" + value + "'"
}

// request is what the body names.
type request struct {
	project      string
	repositories []string
}

// requestIn reads the body {"project": "<slug>", "repositories": [...]}. The
// body is taken as raw text: no Content-Type is needed. The project is
// required, also when no repository is named: a caller who leaves it out does
// not know whose versions it asks for. An object without repositories, or with
// null, names no repository. why is the tail of the 400 message, or "".
func requestIn(raw []byte) (req request, why string) {
	if strings.TrimSpace(string(raw)) == "" {
		return req, "it is empty"
	}
	var document any
	if err := json.Unmarshal(raw, &document); err != nil {
		return req, err.Error()
	}
	object, isObject := document.(map[string]any)
	if !isObject {
		return req, "not an object"
	}
	switch project := object["project"].(type) {
	case nil:
		return req, "project is missing"
	case string:
		req.project = project
	default:
		return req, "project is not a string"
	}
	value := object["repositories"]
	if value == nil {
		return req, ""
	}
	list, isList := value.([]any)
	if !isList {
		return req, "repositories is not an array"
	}
	for _, element := range list {
		name, isString := element.(string)
		if !isString {
			return req, "every repository must be a string"
		}
		req.repositories = append(req.repositories, name)
	}
	return req, ""
}
