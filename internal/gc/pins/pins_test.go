package pins

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
)

// The documents of the Java tests (GcSuppliedPinsTest).
const (
	deploymentsDoc = `{"pins":[
	  {"applicationName":"qits-artifacts","shas":["aaaa","bbbb"]},
	  {"applicationName":"qits-ci","shas":["cccc"]}
	]}`
	// ciDaemonDoc is what an older orchestrator still sends as "ciDaemon":
	// the answer of the retired qits-ci. It is no pin source (qits-3827).
	ciDaemonDoc = `{"daemonName":"qits-ci-daemon","daemonVersion":"2026.805.1",
	  "previousDaemonVersion":"2026.804.9","source":"adopted"}`
	dependenciesDoc = `{"generatedAt":"2026-09-04T20:00:00Z",
	  "repositories":[{"name":"qits-githost-service","status":"OK"}],
	  "pins":[
	    {"ecosystem":"maven","name":"eu.wohlben.qits:qits-blobstore","version":"2026.903.85122",
	     "repository":"qits-githost-service","manifestPath":"pom.xml"},
	    {"ecosystem":"npm","name":"@qits/ui-components","version":"2026.902.204627",
	     "repository":"qits-spa-home","manifestPath":"package.json"},
	    {"ecosystem":"docker","name":"qits/workspace-base","version":"2026.902.143920",
	     "repository":"qits-workspace-daemon","manifestPath":"docker/Dockerfile"},
	    {"ecosystem":"daemon","name":"qits-platform-access-cli","version":"2026.917.65806",
	     "repository":"qits-platform-access-cli","manifestPath":"pom.xml",
	     "via":"eu.wohlben.qits:qits-platform-access-cli-binary"}
	  ]}`
	workspaceLaunchesDoc = `{"generatedAt":"2026-09-05T06:00:00Z",
	  "pins":[
	    {"image":"qits/workspace","version":"2026.903.120000","launches":"workspace"},
	    {"image":"qits/workspace-editor","version":"2026.904.100239","launches":"editor"}
	  ]}`
	projectLaunchesDoc = `{"generatedAt":"2026-09-05T06:00:00Z",
	  "pins":[
	    {"image":"qits/project-agent","version":"2026.903.090000","launches":"agent"}
	  ]}`
	// runnerImagesDoc is qits-system's answer of GET /system/api/pins
	// (qits-4786): a target's own pin, and the service pin no target runs.
	runnerImagesDoc = `{"generatedAt":"2026-12-22T22:00:00Z","pins":[
	    {"image":"qits/qits-system-runner-go","version":"2026.1222.191349","targets":[{"name":"qits-laptop","reason":"PINNED"}]},
	    {"image":"qits/qits-system-runner","version":"2026.1222.221317","targets":[],"service":true}
	  ]}`

	// The smallest documents with which every source answers (GcPinsTest.answering).
	oneDeployment = `{"pins":[{"applicationName":"qits-answering","shas":["2026.1.1"]}]}`
	oneDependency = `{"pins":[{"ecosystem":"maven","name":"eu.wohlben.qits:qits-answering","version":"2026.1.1",
	  "repository":"qits-answering","manifestPath":"pom.xml"}]}`
	noPins = `{"pins":[]}`

	// closed is an address nothing listens on.
	closed = "http://127.0.0.1:1"
)

// documents are the documents of one run; runnerImages only comes supplied. absent in a member means: not
// supplied (supplied mode), or a service nothing listens at (fetch mode).
type documents struct {
	deployments, dependencies, workspaceLaunches, projectLaunches, runnerImages string
}

const absent = "\x00absent"

func all() documents {
	return documents{deploymentsDoc, dependenciesDoc, workspaceLaunchesDoc, projectLaunchesDoc, runnerImagesDoc}
}

func answering() documents {
	return documents{oneDeployment, oneDependency, noPins, noPins, noPins}
}

func (d documents) supplied() *Supplied {
	raw := func(doc string) json.RawMessage {
		if doc == absent {
			return nil
		}
		return json.RawMessage(doc)
	}
	return &Supplied{Deployments: raw(d.deployments), Dependencies: raw(d.dependencies), WorkspaceLaunches: raw(d.workspaceLaunches),
		ProjectLaunches: raw(d.projectLaunches), RunnerImages: raw(d.runnerImages)}
}

// stub is one pin source (StubPinService): it answers every path with one
// status and body, and records the Authorization header of every request.
type stub struct {
	*httptest.Server
	mu             sync.Mutex
	authorizations []string
}

func answer(t *testing.T, status int, body string) *stub {
	t.Helper()
	s := &stub{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.authorizations = append(s.authorizations, r.Header.Get("Authorization"))
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)
	return s
}

func serve(t *testing.T, body string) *stub { return answer(t, http.StatusOK, body) }

type staticToken string

func (s staticToken) Token(context.Context) (string, error) { return string(s), nil }

type noToken struct{}

func (noToken) Token(context.Context) (string, error) {
	return "", errors.New("the idp is out of reach")
}

// reader builds a reader over the four base URLs (deployments,
// maintenance, workspaces, projects), with no token source.
func reader(urls [4]string) *Reader { return readerWith(nil, urls) }

func readerWith(tokens app.TokenSource, urls [4]string) *Reader {
	source := func(base string) settings.PinSource {
		return settings.PinSource{BaseURL: base, Timeout: 5 * time.Second}
	}
	s := settings.Defaults("example.org")
	s.Deployments, s.Maintenance, s.Workspaces, s.Projects = source(urls[0]), source(urls[1]), source(urls[2]), source(urls[3])
	return NewReader(&app.Deps{Tokens: tokens}, s)
}

// nobodySaid is the failure of every run without supplied pins (qits-6007).
const nobodySaid = "nodes-control node images: IllegalStateException: only a request names the images in use on the nodes" +
	" (the member 'nodeImages' of 'pins'), and this one brought no pins; without them nothing is deleted"

// readWithoutPins is a run without supplied pins. It checks that the run is
// incomplete because nobody named the images in use, and returns the pins
// without that source, so that a test can judge the four that were read.
func readWithoutPins(t *testing.T, ctx context.Context, r *Reader) *Pins {
	t.Helper()
	p := r.Read(ctx, nil)
	last := len(p.Sources) - 1
	if p.Complete() || last != 4 || p.Sources[last].Source != "nodes-control" || p.Sources[last].Answered ||
		p.Sources[last].URL != "" || p.Failures[len(p.Failures)-1] != nobodySaid {
		t.Fatalf("a run without supplied pins has to be incomplete: %q %+v", p.Failures, p.Sources)
	}
	p.Failures, p.Sources = p.Failures[:len(p.Failures)-1], p.Sources[:last]
	return p
}

// fetch reads the documents over HTTP, each from a stub of its own. There is
// none for the runner images.
func (d documents) fetch(t *testing.T) *Pins {
	t.Helper()
	var urls [4]string
	for i, doc := range []string{d.deployments, d.dependencies, d.workspaceLaunches, d.projectLaunches} {
		urls[i] = closed
		if doc != absent {
			urls[i] = serve(t, doc).URL
		}
	}
	return readWithoutPins(t, context.Background(), reader(urls))
}

func source(t *testing.T, p *Pins, name string) Source {
	t.Helper()
	for _, s := range p.Sources {
		if s.Source == name {
			return s
		}
	}
	t.Fatalf("no pin source named %s in %+v", name, p.Sources)
	return Source{}
}

func members(s Set) []string {
	list := sorted(s)
	return list
}

func equal(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s:\n got  %#v\n want %#v", what, got, want)
	}
}

func contains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%q does not contain %q", text, part)
		}
	}
}

// read reads the documents as supplied ones.
func (d documents) read() *Pins {
	return reader([4]string{closed, closed, closed, closed}).Read(context.Background(), d.supplied())
}

// bothWays runs check on the documents supplied and on the same documents
// fetched: the fold is one, whoever produced the documents. prefix is
// "supplied: " or "".
func bothWays(t *testing.T, d documents, check func(t *testing.T, p *Pins, prefix string)) {
	t.Helper()
	t.Run("supplied", func(t *testing.T) {
		check(t, d.read(), suppliedPrefix)
	})
	t.Run("fetched", func(t *testing.T) { check(t, d.fetch(t), "") })
}

// onlySupplied is bothWays for the runner images, which nobody fetches.
func onlySupplied(t *testing.T, d documents, check func(t *testing.T, p *Pins, prefix string)) {
	t.Helper()
	check(t, d.read(), suppliedPrefix)
}

// --- GcPinsTest ---------------------------------------------------------------------------------

// GcPinsTest.everyPinSourceFailingIsReportedRatherThanThrown
func TestEveryPinSourceFailingIsReportedRatherThanThrown(t *testing.T) {
	p := readWithoutPins(t, context.Background(), reader([4]string{
		closed + "/deployments/api", closed + "/maintenance/api", closed + "/workspaces/api", closed + "/projects/api",
	}))

	if p.Complete() {
		t.Fatal("complete with no source in reach")
	}
	equal(t, "failures", len(p.Failures), 4)
	contains(t, p.WhyIncomplete(), "qits-platform-deployments", "qits-platform-maintenance", "qits-workspaces", "qits-projects")
	equal(t, "sources", len(p.Sources), 4)

	cd := source(t, p, "qits-platform-deployments")
	equal(t, "answered", cd.Answered, false)
	equal(t, "url", cd.URL, closed+"/deployments/api/pins")
	contains(t, cd.Outcome, "qits-platform-deployments")
	equal(t, "pinCount", cd.PinCount, 0)
	equal(t, "keeps", cd.Keeps, []string{})
	equal(t, "maintenance url", source(t, p, "qits-platform-maintenance").URL, closed+"/maintenance/api/pins")
	equal(t, "workspaces url", source(t, p, "qits-workspaces").URL, closed+"/workspaces/api/pins")
	equal(t, "projects url", source(t, p, "qits-projects").URL, closed+"/projects/api/pins")

	// The whole failure sentence: source, kind, the Java exception name, the
	// reader's sentence with the URL.
	for i, want := range []string{
		"qits-platform-deployments deployment pins: IllegalStateException: qits-platform-deployments unreachable at " + closed + "/deployments/api/pins: ",
		"qits-platform-maintenance dependency pins: IllegalStateException: qits-platform-maintenance unreachable at " + closed + "/maintenance/api/pins: ",
		"qits-workspaces launch pins: IllegalStateException: qits-workspaces unreachable at " + closed + "/workspaces/api/pins: ",
		"qits-projects launch pins: IllegalStateException: qits-projects unreachable at " + closed + "/projects/api/pins: ",
	} {
		if !strings.HasPrefix(p.Failures[i], want) || !strings.Contains(p.Failures[i], "connection refused") {
			t.Errorf("failure %d is %q, want it to start with %q and name the refused connection", i, p.Failures[i], want)
		}
		equal(t, "the outcome is the failure", p.Sources[i].Outcome, p.Failures[i])
	}

	for name, set := range map[string]Set{
		"maven": p.MavenDependencies, "npm": p.NpmDependencies, "docker": p.ManifestImages, "daemon": p.DaemonDependencies,
		"go": p.GoDependencies, "workspaces": p.WorkspaceLaunchImages, "projects": p.ProjectLaunchImages, "runners": p.RunnerImages,
	} {
		if set == nil || len(set) != 0 {
			t.Errorf("the %s set is %v, want empty and not nil", name, set)
		}
	}
}

// GcPinsTest.aSourceThatAnsweredReportsItsUrlItsCountsAndTheKeepsItProduced
func TestASourceThatAnsweredReportsItsCountsAndTheKeepsItProduced(t *testing.T) {
	d := answering()
	d.deployments = `{"pins":[{"applicationName":"qits-ci","shas":["aaaa","bbbb"]},
	  {"applicationName":"qits-platform-deployments","shas":["cccc"]}]}`
	bothWays(t, d, func(t *testing.T, p *Pins, prefix string) {
		if !p.Complete() {
			t.Fatal(p.WhyIncomplete())
		}
		cd := source(t, p, prefix+"qits-platform-deployments")
		equal(t, "answered", cd.Answered, true)
		equal(t, "pinCount: applications", cd.PinCount, 2)
		equal(t, "keeps", cd.Keeps, []string{"qits-ci:aaaa", "qits-ci:bbbb", "qits-platform-deployments:cccc"})
		equal(t, "outcome", cd.Outcome, "2 application pins over 3 image shas — what is serving, and what a rollback would restore")
		if cd.TookMillis < 0 {
			t.Errorf("tookMillis is %d", cd.TookMillis)
		}
		if prefix == "" && !strings.HasSuffix(cd.URL, "/pins") {
			t.Errorf("url is %q", cd.URL)
		}
	})
}

// GcPinsTest.theConsumptionSourceFoldsIntoEachEcosystemsOwnCoordinateSpelling
func TestTheDependencySourceFoldsIntoEachEcosystemsOwnSpelling(t *testing.T) {
	d := answering()
	d.dependencies = `{"pins":[
	  {"ecosystem":"maven","name":"eu.wohlben.qits:qits-blobstore","version":"2026.903.85122","repository":"qits-githost-service","manifestPath":"pom.xml"},
	  {"ecosystem":"npm","name":"@qits/ui-components","version":"2026.902.204627","repository":"qits-spa-home","manifestPath":"package.json"},
	  {"ecosystem":"docker","name":"qits/workspace-base","version":"2026.902.143920","repository":"qits-workspace-daemon","manifestPath":"docker/Dockerfile"},
	  {"ecosystem":"maven","name":"eu.wohlben.qits:qits-blobstore","version":"2026.903.85122","repository":"qits-ci-service","manifestPath":"pom.xml"}]}`
	bothWays(t, d, func(t *testing.T, p *Pins, prefix string) {
		if !p.Complete() {
			t.Fatal(p.WhyIncomplete())
		}
		equal(t, "maven", members(p.MavenDependencies), []string{"eu.wohlben.qits:qits-blobstore:2026.903.85122"})
		equal(t, "npm", members(p.NpmDependencies), []string{"@qits/ui-components@2026.902.204627"})
		equal(t, "docker", members(p.ManifestImages), []string{"qits/workspace-base:2026.902.143920"})
		equal(t, "maven match", p.PinsMavenCoordinate("eu.wohlben.qits:qits-blobstore:2026.903.85122"), ByManifest)
		equal(t, "npm match", p.PinsNpmCoordinate("@qits/ui-components@2026.902.204627"), ByManifest)
		equal(t, "image match", p.PinsManifestImage("qits/workspace-base", "2026.902.143920"), ByManifest)

		m := source(t, p, prefix+"qits-platform-maintenance")
		equal(t, "pinCount: references", m.PinCount, 4)
		equal(t, "keeps: three coordinates of four references", m.Keeps, []string{
			"@qits/ui-components@2026.902.204627", "eu.wohlben.qits:qits-blobstore:2026.903.85122", "qits/workspace-base:2026.902.143920"})
		equal(t, "outcome", m.Outcome,
			"4 manifest references over 3 coordinates (1 maven, 1 npm, 1 docker, 0 daemon, 0 go) — what repositories on main still build against")
	})
}

// GcPinsTest.aDaemonPinFoldsOnTheDaemonAdaptersOwnIdentitySpellingAndCarriesItsOwnReason
func TestADaemonPinFoldsOnTheDaemonSpellingWithItsOwnReason(t *testing.T) {
	d := answering()
	d.dependencies = `{"pins":[
	  {"ecosystem":"maven","name":"eu.wohlben.qits:qits-platform-access-cli-binary","version":"2026.917.65806","repository":"qits-ci-service","manifestPath":"pom.xml"},
	  {"ecosystem":"daemon","name":"qits-platform-access-cli","version":"2026.917.65806","repository":"qits-platform-access-cli","manifestPath":"pom.xml"},
	  {"ecosystem":"go","name":"qits.example.org/access-client","version":"v0.20261204.81632","repository":"qits-network-access-service","manifestPath":"go.mod"}]}`
	bothWays(t, d, func(t *testing.T, p *Pins, prefix string) {
		if !p.Complete() {
			t.Fatal(p.WhyIncomplete())
		}
		equal(t, "daemon set", members(p.DaemonDependencies), []string{"qits-platform-access-cli@2026.917.65806"})
		equal(t, "carried", p.PinsCarriedDaemon("qits-platform-access-cli@2026.917.65806"), ByCarriedDaemon)
		equal(t, "another daemon's version", p.PinsCarriedDaemon("qits-ci-daemon@2026.917.65806"), "")
		equal(t, "go set", members(p.GoDependencies), []string{"qits.example.org/access-client@v0.20261204.81632"})
		equal(t, "go match", p.PinsGoCoordinate("qits.example.org/access-client@v0.20261204.81632"), ByManifest)

		m := source(t, p, prefix+"qits-platform-maintenance")
		equal(t, "pinCount", m.PinCount, 3)
		equal(t, "keeps: the carrier and what it carries", m.Keeps, []string{
			"eu.wohlben.qits:qits-platform-access-cli-binary:2026.917.65806",
			"qits-platform-access-cli@2026.917.65806",
			"qits.example.org/access-client@v0.20261204.81632"})
		equal(t, "outcome", m.Outcome,
			"3 manifest references over 3 coordinates (1 maven, 0 npm, 0 docker, 1 daemon, 1 go) — what repositories on main still build against")
	})
}

// GcPinsTest.theTwoLaunchSourcesAreSeparateKeepSets
func TestTheTwoLaunchSourcesAreSeparateKeepSets(t *testing.T) {
	d := answering()
	d.workspaceLaunches = workspaceLaunchesDoc
	d.projectLaunches = `{"pins":[{"image":"qits/project-agent","version":"2026.903.090000","launches":"agent"},
	  {"image":"qits/workspace","version":"2026.903.120000","launches":"refinement"}]}`
	bothWays(t, d, func(t *testing.T, p *Pins, prefix string) {
		if !p.Complete() {
			t.Fatal(p.WhyIncomplete())
		}
		equal(t, "workspace set", members(p.WorkspaceLaunchImages), []string{"qits/workspace-editor:2026.904.100239", "qits/workspace:2026.903.120000"})
		equal(t, "project set", members(p.ProjectLaunchImages), []string{"qits/project-agent:2026.903.090000", "qits/workspace:2026.903.120000"})
		equal(t, "workspace match", p.PinsWorkspaceLaunchImage("qits/workspace", "2026.903.120000"), ByWorkspaceLaunch)
		equal(t, "project match", p.PinsProjectLaunchImage("qits/project-agent", "2026.903.090000"), ByProjectLaunch)
		equal(t, "the editor is not a project launch", p.PinsProjectLaunchImage("qits/workspace-editor", "2026.904.100239"), "")

		w := source(t, p, prefix+"qits-workspaces")
		equal(t, "pinCount", w.PinCount, 2)
		equal(t, "keeps", w.Keeps, []string{"qits/workspace-editor:2026.904.100239", "qits/workspace:2026.903.120000"})
		equal(t, "outcome", w.Outcome, "2 launch images over 2 coordinates — what a workspace or editor start would pull TODAY")
		pr := source(t, p, prefix+"qits-projects")
		equal(t, "projects pinCount", pr.PinCount, 2)
		equal(t, "projects outcome", pr.Outcome, "2 launch images over 2 coordinates — what an agent or refinement start would pull TODAY")
	})
}

// GcPinsTest.anEffectiveSourceThatCannotAnswerFailsTheRunAndLeavesNoHalfFoldedKeepSet
func TestALaunchSourceThatCannotAnswerFailsTheRunAndLeavesNoKeeps(t *testing.T) {
	d := answering()
	d.workspaceLaunches = absent
	d.projectLaunches = `{"pins":[{"image":"qits/project-agent","version":"1","launches":"agent"}]}`
	bothWays(t, d, func(t *testing.T, p *Pins, prefix string) {
		if p.Complete() {
			t.Fatal("complete without the workspaces source")
		}
		equal(t, "failures", len(p.Failures), 1)
		contains(t, p.WhyIncomplete(), "qits-workspaces", "launch pins")
		equal(t, "workspace set", len(p.WorkspaceLaunchImages), 0)
		equal(t, "workspaces answered", source(t, p, prefix+"qits-workspaces").Answered, false)
		equal(t, "projects answered: one outage, named once", source(t, p, prefix+"qits-projects").Answered, true)
		equal(t, "project set", members(p.ProjectLaunchImages), []string{"qits/project-agent:1"})
	})
}

// GcPinsTest.anEmptyDeploymentAnswerFailsTheRun
func TestAnEmptyDeploymentAnswerFailsTheRun(t *testing.T) {
	d := answering()
	d.deployments = noPins
	bothWays(t, d, func(t *testing.T, p *Pins, prefix string) {
		equal(t, "failures", p.Failures, []string{prefix + "qits-platform-deployments deployment pins: IllegalStateException: " +
			"answered no deployment pins at all, which a live platform never has; refusing it rather than reading it as nothing pinned"})
		equal(t, "answered", source(t, p, prefix+"qits-platform-deployments").Answered, false)
		equal(t, "deployments", len(p.Deployments), 0)
	})
}

// GcPinsTest.anEmptyMaintenanceAnswerFailsTheRunAndLeavesNoHalfFoldedKeepSet
func TestAnEmptyMaintenanceAnswerFailsTheRun(t *testing.T) {
	d := answering()
	d.dependencies = noPins
	bothWays(t, d, func(t *testing.T, p *Pins, prefix string) {
		equal(t, "failures", p.Failures, []string{prefix + "qits-platform-maintenance dependency pins: IllegalStateException: " +
			"answered no dependency pins at all, which a live platform never has; refusing it rather than reading it as nothing pinned"})
		equal(t, "answered", source(t, p, prefix+"qits-platform-maintenance").Answered, false)
		equal(t, "daemon set", len(p.DaemonDependencies), 0)
	})
}

// GcPinsTest.theDefaultAnsweringCollectorIsComplete
func TestTheSmallestAnswersAreComplete(t *testing.T) {
	bothWays(t, answering(), func(t *testing.T, p *Pins, prefix string) {
		if !p.Complete() {
			t.Fatal(p.WhyIncomplete())
		}
		names := []string{"qits-platform-deployments", "qits-platform-maintenance", "qits-workspaces", "qits-projects"}
		if prefix == suppliedPrefix {
			names = append(names, "qits-system")
		}
		equal(t, "sources", len(p.Sources), len(names))
		for i, name := range names {
			equal(t, "order", p.Sources[i].Source, prefix+name)
		}
		equal(t, "failures are empty, not nil", p.Failures, []string{})
	})
}

// --- GcSuppliedPinsTest ---------------------------------------------------------------------------

// GcSuppliedPinsTest.suppliedDocumentsProduceTheSameKeepsAsFetchedOnes
func TestSuppliedDocumentsProduceTheSameKeepsAsFetchedOnes(t *testing.T) {
	fetched := all().fetch(t)
	supplied := reader([4]string{closed, closed, closed, closed}).Read(context.Background(), all().supplied())

	if !supplied.Complete() || !fetched.Complete() {
		t.Fatal(supplied.WhyIncomplete(), fetched.WhyIncomplete())
	}
	equal(t, "deployments", supplied.Deployments, fetched.Deployments)
	equal(t, "maven", supplied.MavenDependencies, fetched.MavenDependencies)
	equal(t, "npm", supplied.NpmDependencies, fetched.NpmDependencies)
	equal(t, "docker", supplied.ManifestImages, fetched.ManifestImages)
	equal(t, "daemon", supplied.DaemonDependencies, fetched.DaemonDependencies)
	equal(t, "go", supplied.GoDependencies, fetched.GoDependencies)
	equal(t, "workspaces", supplied.WorkspaceLaunchImages, fetched.WorkspaceLaunchImages)
	equal(t, "projects", supplied.ProjectLaunchImages, fetched.ProjectLaunchImages)
	equal(t, "cd", supplied.PinsImageTag("qits-artifacts", "bbbb"), ByCD)
	equal(t, "manifest", supplied.PinsMavenCoordinate("eu.wohlben.qits:qits-blobstore:2026.903.85122"), ByManifest)
	equal(t, "carried", supplied.PinsCarriedDaemon("qits-platform-access-cli@2026.917.65806"), ByCarriedDaemon)
	equal(t, "workspace launch", supplied.PinsWorkspaceLaunchImage("qits/workspace", "2026.903.120000"), ByWorkspaceLaunch)
	equal(t, "project launch", supplied.PinsProjectLaunchImage("qits/project-agent", "2026.903.090000"), ByProjectLaunch)
	equal(t, "runner image", supplied.PinsRunnerImage("qits/qits-system-runner-go", "2026.1222.191349"), ByRunnerImage)
	for _, name := range []string{"qits-platform-deployments", "qits-platform-maintenance", "qits-workspaces", "qits-projects"} {
		f, s := source(t, fetched, name), source(t, supplied, "supplied: "+name)
		equal(t, name+": the same keeps, whichever way the document came", s.Keeps, f.Keeps)
		equal(t, name+": the same outcome", s.Outcome, f.Outcome)
		equal(t, name+": the same count", s.PinCount, f.PinCount)
	}
}

// GcSuppliedPinsTest.aSuppliedSourceIsNamedAsSuppliedAndReportsNoUrl
func TestASuppliedSourceIsNamedAsSuppliedAndReportsNoURL(t *testing.T) {
	p := reader([4]string{closed, closed, closed, closed}).Read(context.Background(), all().supplied())
	cd := source(t, p, "supplied: qits-platform-deployments")
	equal(t, "answered", cd.Answered, true)
	equal(t, "pinCount", cd.PinCount, 2)
	for _, name := range []string{"qits-platform-deployments", "qits-platform-maintenance", "qits-workspaces", "qits-projects", "qits-system"} {
		equal(t, name+" url", source(t, p, "supplied: "+name).URL, "")
	}
}

// GcSuppliedPinsTest.aMissingMemberIsAnUnansweredSourceRatherThanNothingPinned
func TestAMissingMemberIsAnUnansweredSource(t *testing.T) {
	r := reader([4]string{closed, closed, closed, closed})
	cases := []struct {
		name    string
		without func(d *documents)
		failure string
		check   func(t *testing.T, p *Pins)
	}{
		{"deployments", func(d *documents) { d.deployments = absent },
			"supplied: qits-platform-deployments deployment pins: IllegalStateException: no 'deployments' document was supplied, so this source is unanswered",
			func(t *testing.T, p *Pins) { equal(t, "deployments", len(p.Deployments), 0) }},
		{"dependencies", func(d *documents) { d.dependencies = absent },
			"supplied: qits-platform-maintenance dependency pins: IllegalStateException: no 'dependencies' document was supplied, so this source is unanswered",
			func(t *testing.T, p *Pins) { equal(t, "nothing half-folded", len(p.MavenDependencies), 0) }},
		{"workspaceLaunches", func(d *documents) { d.workspaceLaunches = absent },
			"supplied: qits-workspaces launch pins: IllegalStateException: no 'workspaceLaunches' document was supplied, so this source is unanswered",
			func(t *testing.T, p *Pins) {
				equal(t, "nothing half-folded", len(p.WorkspaceLaunchImages), 0)
				if len(p.ProjectLaunchImages) == 0 {
					t.Error("the twin that did answer lost its keeps")
				}
			}},
		{"projectLaunches", func(d *documents) { d.projectLaunches = absent },
			"supplied: qits-projects launch pins: IllegalStateException: no 'projectLaunches' document was supplied, so this source is unanswered",
			func(t *testing.T, p *Pins) { equal(t, "nothing half-folded", len(p.ProjectLaunchImages), 0) }},
		// qits-4786: the runner images are required like the other four.
		{"runnerImages", func(d *documents) { d.runnerImages = absent },
			"supplied: qits-system runner image pins: IllegalStateException: no 'runnerImages' document was supplied, so this source is unanswered",
			func(t *testing.T, p *Pins) { equal(t, "nothing half-folded", len(p.RunnerImages), 0) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := all()
			c.without(&d)
			p := r.Read(context.Background(), d.supplied())
			equal(t, "failures", p.Failures, []string{c.failure})
			c.check(t, p)
		})
	}
	t.Run("none", func(t *testing.T) {
		p := r.Read(context.Background(), &Supplied{})
		equal(t, "every source is asked, so no outage hides", len(p.Failures), 5)
		equal(t, "sources", len(p.Sources), 5)
	})
	t.Run("a JSON null member", func(t *testing.T) {
		d := all().supplied()
		d.Dependencies = json.RawMessage("null")
		p := r.Read(context.Background(), d)
		contains(t, p.WhyIncomplete(), "no 'dependencies' document was supplied")
	})
	// qits-ci is retired (qits-3827): its "ciDaemon", whatever an older
	// orchestrator sends in it, is no source at all, neither a failure nor
	// a keep.
	for name, ci := range map[string]string{"absent": "", "null": `,"ciDaemon":null`, "a pin": `,"ciDaemon":` + ciDaemonDoc,
		"a document no parser reads": `,"ciDaemon":"2026.805.1"`} {
		t.Run("ciDaemon "+name, func(t *testing.T) {
			d, err := ParseSupplied([]byte(`{"pins":{"deployments":` + deploymentsDoc + ci + `,"dependencies":` + dependenciesDoc +
				`,"workspaceLaunches":` + workspaceLaunchesDoc + `,"projectLaunches":` + projectLaunchesDoc +
				`,"runnerImages":` + runnerImagesDoc + `}}`))
			if err != nil || d == nil {
				t.Fatal(d, err)
			}
			p := r.Read(context.Background(), d)
			if !p.Complete() || len(p.Sources) != 5 {
				t.Fatalf("%s: %v %+v", name, p.Failures, p.Sources)
			}
			for _, s := range p.Sources {
				if strings.Contains(s.Source, "qits-ci") {
					t.Errorf("a ci source: %+v", s)
				}
			}
			equal(t, "no daemon keep", members(p.DaemonDependencies), []string{"qits-platform-access-cli@2026.917.65806"})
		})
	}
}

// GcSuppliedPinsTest.anEmptyPinsArrayIsAnAnswerOnlyWhereThePlatformCanTrulyHaveNone
func TestAnEmptyPinsArrayIsAnAnswerOnlyWhereThePlatformCanHaveNone(t *testing.T) {
	bothWays(t, documents{noPins, noPins, noPins, noPins, noPins}, func(t *testing.T, p *Pins, prefix string) {
		equal(t, "failures", len(p.Failures), 2)
		equal(t, "cd", source(t, p, prefix+"qits-platform-deployments").Answered, false)
		equal(t, "maintenance", source(t, p, prefix+"qits-platform-maintenance").Answered, false)
		equal(t, "maven", len(p.MavenDependencies), 0)
		w := source(t, p, prefix+"qits-workspaces")
		equal(t, "workspaces", w.Answered, true)
		equal(t, "workspaces outcome", w.Outcome, "0 launch images over 0 coordinates — what a workspace or editor start would pull TODAY")
		equal(t, "workspaces keeps", w.Keeps, []string{})
		equal(t, "workspace set", len(p.WorkspaceLaunchImages), 0)
		equal(t, "projects", source(t, p, prefix+"qits-projects").Answered, true)
		equal(t, "project set", len(p.ProjectLaunchImages), 0)
		if prefix != suppliedPrefix {
			return
		}
		// qits-4786: a fleet with no target pins no runner image.
		r := source(t, p, prefix+"qits-system")
		equal(t, "runners", r.Answered, true)
		equal(t, "runners outcome", r.Outcome, "0 runner image pins over 0 coordinates (0 target, 0 service) — what a runner is pinned to or runs")
		equal(t, "runner set", len(p.RunnerImages), 0)
	})
}

// GcSuppliedPinsTest.aSuppliedDocumentThisCannotReadIsRefusedRatherThanReadAsNoPins,
// with the wrong shapes of the readers' own tests: every sentence, with the
// supplied document and with the URL in it.
func TestADocumentThisCannotReadIsRefused(t *testing.T) {
	type change func(d *documents)
	cases := []struct {
		name    string
		change  change
		source  string // the failed source
		kind    string
		message string // the parser's sentence; %s is the origin
		clears  func(p *Pins) Set
	}{
		// CdHttpDeploymentPinsTest.aShapeThisCannotReadIsRefusedRatherThanReadAsNoPins
		{"deployments without pins", func(d *documents) { d.deployments = `{"deployments":[]}` }, "qits-platform-deployments", "deployment pins",
			"qits-platform-deployments answered without a 'pins' array for %s", nil},
		{"deployments pins not an array", func(d *documents) { d.deployments = `{"pins":{}}` }, "qits-platform-deployments", "deployment pins",
			"qits-platform-deployments answered without a 'pins' array for %s", nil},
		{"deployments not an object", func(d *documents) { d.deployments = `[]` }, "qits-platform-deployments", "deployment pins",
			"qits-platform-deployments answered a non-object body for %s", nil},
		{"a deployment pin without shas", func(d *documents) { d.deployments = `{"pins":[{"applicationName":"qits-platform-deployments"}]}` },
			"qits-platform-deployments", "deployment pins", "qits-platform-deployments returned a pin with no applicationName or no shas array", nil},
		{"a deployment pin without a name", func(d *documents) { d.deployments = `{"pins":[{"applicationName":null,"shas":[]}]}` },
			"qits-platform-deployments", "deployment pins", "qits-platform-deployments returned a pin with no applicationName or no shas array", nil},
		{"a deployment pin that is no object", func(d *documents) { d.deployments = `{"pins":["qits-ci"]}` },
			"qits-platform-deployments", "deployment pins", "qits-platform-deployments returned a pin with no applicationName or no shas array", nil},
		{"a good deployment pin before a bad one", func(d *documents) {
			d.deployments = `{"pins":[{"applicationName":"qits-ci","shas":["aaaa"]},{"applicationName":"qits-idp"}]}`
		}, "qits-platform-deployments", "deployment pins", "qits-platform-deployments returned a pin with no applicationName or no shas array",
			func(p *Pins) Set { return p.Deployments["qits-ci"] }},

		// MaintenanceHttpDependencyPinsTest.aShapeThisCannotReadIsRefusedRatherThanReadAsNothingReferenced
		{"dependencies without pins", func(d *documents) { d.dependencies = `{"repositories":[]}` }, "qits-platform-maintenance", "dependency pins",
			"qits-platform-maintenance answered without a 'pins' array for %s", nil},
		{"dependencies with repositories that are no array", func(d *documents) { d.dependencies = `{"repositories":5,"pins":[]}` },
			"qits-platform-maintenance", "dependency pins", "qits-platform-maintenance answered a non-array 'repositories' for %s", nil},
		{"dependencies not an object", func(d *documents) { d.dependencies = `5` }, "qits-platform-maintenance", "dependency pins",
			"qits-platform-maintenance answered a non-object body for %s", nil},
		{"a dependency pin without a version", func(d *documents) { d.dependencies = `{"pins":[{"ecosystem":"maven","name":"g:a"}]}` },
			"qits-platform-maintenance", "dependency pins", "qits-platform-maintenance returned a pin with no ecosystem, name or version", nil},
		{"a dependency pin with a blank name", func(d *documents) { d.dependencies = `{"pins":[{"ecosystem":"maven","name":"  ","version":"1"}]}` },
			"qits-platform-maintenance", "dependency pins", "qits-platform-maintenance returned a pin with no ecosystem, name or version", nil},
		// MaintenanceHttpDependencyPinsTest.anEcosystemThisStoreCannotFileIsRefusedRatherThanSkipped:
		// one unknown ecosystem fails the whole source, also after good pins.
		{"an ecosystem this store cannot file", func(d *documents) {
			d.dependencies = `{"pins":[{"ecosystem":"maven","name":"g:a","version":"1"},{"ecosystem":"gitlink","name":"qits-ci","version":"abc"}]}`
		}, "qits-platform-maintenance", "dependency pins",
			"qits-platform-maintenance returned a pin for an ecosystem this store cannot file: gitlink",
			func(p *Pins) Set { return p.MavenDependencies }},

		// WorkspacesHttpLaunchPinsTest.aShapeThisCannotReadIsRefusedRatherThanReadAsNothingLaunched,
		// everyRefusalNamesThisServiceAndNotItsTwin
		{"workspaces without pins", func(d *documents) { d.workspaceLaunches = `{"images":[]}` }, "qits-workspaces", "launch pins",
			"qits-workspaces answered without a 'pins' array for %s", nil},
		{"workspaces not an object", func(d *documents) { d.workspaceLaunches = `true` }, "qits-workspaces", "launch pins",
			"qits-workspaces answered a non-object body for %s", nil},
		{"a workspace pin without a version", func(d *documents) {
			d.workspaceLaunches = `{"pins":[{"image":"qits/workspace","version":"1"},{"image":"qits/workspace"}]}`
		}, "qits-workspaces", "launch pins", "qits-workspaces returned a pin with no image or no version",
			func(p *Pins) Set { return p.WorkspaceLaunchImages }},
		// ProjectsHttpLaunchPinsTest.theUrlIsTheConfiguredBasePlusPinsAndTheRefusalNamesThisServiceAlone
		{"projects without pins", func(d *documents) { d.projectLaunches = `{"launches":[]}` }, "qits-projects", "launch pins",
			"qits-projects answered without a 'pins' array for %s", nil},
		{"a project pin without a version", func(d *documents) { d.projectLaunches = `{"pins":[{"image":"qits/project-agent","launches":"agent"}]}` },
			"qits-projects", "launch pins", "qits-projects returned a pin with no image or no version",
			func(p *Pins) Set { return p.ProjectLaunchImages }},

		// qits-4786: the runner images of qits-system. A shape the parser
		// does not know fails the source, also after a good pin.
		{"runner images without pins", func(d *documents) { d.runnerImages = `{"targets":[]}` }, "qits-system", "runner image pins",
			"qits-system answered without a 'pins' array for %s", nil},
		{"runner images not an object", func(d *documents) { d.runnerImages = `[]` }, "qits-system", "runner image pins",
			"qits-system answered a non-object body for %s", nil},
		{"a runner pin without a version", func(d *documents) {
			d.runnerImages = `{"pins":[{"image":"qits/qits-system-runner-go","version":"1"},{"image":"qits/qits-system-runner-go"}]}`
		}, "qits-system", "runner image pins", "qits-system returned a pin with no image or no version",
			func(p *Pins) Set { return p.RunnerImages }},
		{"a runner image without a repository", func(d *documents) {
			d.runnerImages = `{"pins":[{"image":"qits-system-runner-go","version":"2026.1222.191349"}]}`
		}, "qits-system", "runner image pins", "qits-system returned a runner image that is not <repository>/<image>: qits-system-runner-go", nil},
		{"a runner image with the registry host", func(d *documents) {
			d.runnerImages = `{"pins":[{"image":"registry.qits.example.org/qits/qits-system-runner-go","version":"2026.1222.191349"}]}`
		}, "qits-system", "runner image pins",
			"qits-system returned a runner image that is not <repository>/<image>: registry.qits.example.org/qits/qits-system-runner-go", nil},
		{"a runner image with its tag", func(d *documents) {
			d.runnerImages = `{"pins":[{"image":"qits/qits-system-runner-go:2026.1222.191349","version":"2026.1222.191349"}]}`
		}, "qits-system", "runner image pins",
			"qits-system returned a runner image that is not <repository>/<image>: qits/qits-system-runner-go:2026.1222.191349", nil},
		{"a runner image with an empty segment", func(d *documents) {
			d.runnerImages = `{"pins":[{"image":"qits//qits-system-runner-go","version":"1"}]}`
		}, "qits-system", "runner image pins", "qits-system returned a runner image that is not <repository>/<image>: qits//qits-system-runner-go", nil},
		{"a runner version that is a whole reference", func(d *documents) {
			d.runnerImages = `{"pins":[{"image":"qits/qits-system-runner-go","version":"qits/qits-system-runner-go:1"}]}`
		}, "qits-system", "runner image pins", "qits-system returned a runner image version that is not a tag: qits/qits-system-runner-go:1", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := all()
			c.change(&d)
			way := bothWays
			if c.source == "qits-system" {
				way = onlySupplied
			}
			way(t, d, func(t *testing.T, p *Pins, prefix string) {
				failed := source(t, p, prefix+c.source)
				origin := suppliedOrigin
				if prefix == "" {
					origin = failed.URL
				}
				want := prefix + c.source + " " + c.kind + ": IllegalStateException: " + strings.ReplaceAll(c.message, "%s", origin)
				equal(t, "failures", p.Failures, []string{want})
				equal(t, "answered", failed.Answered, false)
				equal(t, "outcome", failed.Outcome, want)
				equal(t, "pinCount", failed.PinCount, 0)
				equal(t, "keeps", failed.Keeps, []string{})
				if c.clears != nil && len(c.clears(p)) != 0 {
					t.Errorf("the failed source left keeps behind: %v", c.clears(p))
				}
			})
		})
	}
}

// GcSuppliedPinsTest.noBodyAndNoPinsMemberBothMeanReadThemOverHttp, and the
// body rules of GcPlanController.suppliedPins.
func TestParseSupplied(t *testing.T) {
	for _, body := range []string{"", "   ", "\n\t", "null", " null ", "{}", `{"pins":null}`, `{"other":1}`} {
		got, err := ParseSupplied([]byte(body))
		if got != nil || err != nil {
			t.Errorf("ParseSupplied(%q) = %v, %v; want fetch mode", body, got, err)
		}
	}
	if got, err := ParseSupplied(nil); got != nil || err != nil {
		t.Errorf("ParseSupplied(nil) = %v, %v", got, err)
	}

	const pinsShape = "'pins' must be an object holding 'deployments', 'dependencies', 'workspaceLaunches', 'projectLaunches' and 'runnerImages'"
	for body, want := range map[string]string{
		`[]`:           "the gc request body must be a JSON object",
		`5`:            "the gc request body must be a JSON object",
		`"pins"`:       "the gc request body must be a JSON object",
		`true`:         "the gc request body must be a JSON object",
		`{"pins":5}`:   pinsShape,
		`{"pins":[]}`:  pinsShape,
		`{"pins":"x"}`: pinsShape,
	} {
		got, err := ParseSupplied([]byte(body))
		if got != nil || err == nil || err.Error() != want {
			t.Errorf("ParseSupplied(%q) = %v, %v; want the error %q", body, got, err, want)
		}
	}
	for _, body := range []string{`{`, `{"pins":`, `not json`, `{} {}`} {
		got, err := ParseSupplied([]byte(body))
		if got != nil || err == nil {
			t.Errorf("ParseSupplied(%q) = %v, %v; want the parser's error", body, got, err)
		}
	}

	empty, err := ParseSupplied([]byte(`{"pins":{}}`))
	if err != nil || empty == nil {
		t.Fatalf(`ParseSupplied({"pins":{}}) = %v, %v; want supplied mode`, empty, err)
	}
	equal(t, "an empty pins object leaves every source unanswered",
		len(reader([4]string{closed, closed, closed, closed}).Read(context.Background(), empty).Failures), 5)

	// The extra members (an old orchestrator's configuredImages and the
	// retired qits-ci's ciDaemon) and a member beside "pins" are ignored.
	whole, err := ParseSupplied([]byte(`{"later":true,"pins":{"deployments":` + deploymentsDoc + `,"ciDaemon":` + ciDaemonDoc +
		`,"dependencies":` + dependenciesDoc + `,"configuredImages":{"pins":[]},"workspaceLaunches":` + workspaceLaunchesDoc +
		`,"projectLaunches":` + projectLaunchesDoc + `,"runnerImages":` + runnerImagesDoc + `}}`))
	if err != nil || whole == nil {
		t.Fatal(whole, err)
	}
	p := reader([4]string{closed, closed, closed, closed}).Read(context.Background(), whole)
	if !p.Complete() {
		t.Fatal(p.WhyIncomplete())
	}
	equal(t, "deployments", source(t, p, "supplied: qits-platform-deployments").PinCount, 2)
	for _, s := range p.Sources {
		if strings.Contains(s.Source, "qits-ci") {
			t.Errorf("the ciDaemon member was read: %+v", s)
		}
	}
	equal(t, "dependencies", source(t, p, "supplied: qits-platform-maintenance").PinCount, 4)
	equal(t, "workspaces", source(t, p, "supplied: qits-workspaces").PinCount, 2)
	equal(t, "projects", source(t, p, "supplied: qits-projects").PinCount, 1)
	equal(t, "runners", source(t, p, "supplied: qits-system").PinCount, 2)

	// qits-4786: an orchestrator that does not send runnerImages yet leaves
	// that source unanswered; the run deletes nothing.
	older, err := ParseSupplied([]byte(`{"pins":{"deployments":` + deploymentsDoc + `,"dependencies":` + dependenciesDoc +
		`,"workspaceLaunches":` + workspaceLaunchesDoc + `,"projectLaunches":` + projectLaunchesDoc + `}}`))
	if err != nil || older == nil || older.RunnerImages != nil {
		t.Fatalf("without runnerImages: %+v, %v", older, err)
	}
	withoutRunners := reader([4]string{closed, closed, closed, closed}).Read(context.Background(), older)
	equal(t, "without runnerImages", withoutRunners.Failures, []string{"supplied: qits-system runner image pins: IllegalStateException: " +
		"no 'runnerImages' document was supplied, so this source is unanswered"})
	equal(t, "without runnerImages, incomplete", withoutRunners.Complete(), false)

	// A null member is a source that did not answer, not an error of the body.
	partly, err := ParseSupplied([]byte(`{"pins":{"deployments":null,"dependencies":` + dependenciesDoc + `}}`))
	if err != nil || partly == nil || partly.Deployments != nil || partly.Dependencies == nil {
		t.Fatalf("a null member: %+v, %v", partly, err)
	}
}

// With supplied documents no HTTP read runs, also for a member that is missing.
func TestSuppliedDocumentsNeverMixWithHTTPReads(t *testing.T) {
	var urls [4]string
	var stubs []*stub
	for i, doc := range []string{deploymentsDoc, dependenciesDoc, workspaceLaunchesDoc, projectLaunchesDoc} {
		s := serve(t, doc)
		stubs, urls[i] = append(stubs, s), s.URL
	}
	d := all()
	d.workspaceLaunches = absent
	p := reader(urls).Read(context.Background(), d.supplied())
	equal(t, "failures", len(p.Failures), 1)
	for i, s := range stubs {
		if len(s.authorizations) != 0 {
			t.Errorf("source %d was asked over HTTP in supplied mode", i)
		}
	}
}

// --- the HTTP readers -------------------------------------------------------------------------------

// CdHttpDeploymentPinsTest.everyApplicationsShasAreReadOffTheNewResponseShape
func TestDeploymentsEveryApplicationsShasAreRead(t *testing.T) {
	d := answering()
	d.deployments = deploymentsDoc
	p := d.fetch(t)
	equal(t, "qits-artifacts", members(p.Deployments["qits-artifacts"]), []string{"aaaa", "bbbb"})
	equal(t, "qits-ci", members(p.Deployments["qits-ci"]), []string{"cccc"})
	equal(t, "applications", len(p.Deployments), 2)
	equal(t, "a match is exact", p.PinsImageTag("qits-ci", "aaaa"), "")
	equal(t, "match", p.PinsImageTag("qits-ci", "cccc"), ByCD)
	equal(t, "outcome", source(t, p, "qits-platform-deployments").Outcome,
		"2 application pins over 3 image shas — what is serving, and what a rollback would restore")
}

// The status, transport and body failures of all four readers:
// CdHttpDeploymentPinsTest.aNon200AndAClosedPortBothRefuseWithTheUrlInTheMessage,
// MaintenanceHttpDependencyPinsTest.aNon200AndAClosedPortBothRefuseWithTheUrlInTheMessage,
// WorkspacesHttpLaunchPinsTest.everyRefusalNamesThisServiceAndNotItsTwin,
// ProjectsHttpLaunchPinsTest.theUrlIsTheConfiguredBasePlusPinsAndTheRefusalNamesThisServiceAlone.
func TestEveryReaderRefusesWithItsServiceAndTheURL(t *testing.T) {
	readers := []struct{ service, kind, suffix string }{
		{"qits-platform-deployments", "deployment pins", "/pins"},
		{"qits-platform-maintenance", "dependency pins", "/pins"},
		{"qits-workspaces", "launch pins", "/pins"},
		{"qits-projects", "launch pins", "/pins"},
	}
	good := []string{oneDeployment, oneDependency, noPins, noPins}
	// read reads with source i at base and the others answering.
	read := func(t *testing.T, i int, base string) (*Pins, string) {
		var urls [4]string
		for j := range urls {
			urls[j] = serve(t, good[j]).URL
		}
		urls[i] = base
		return readWithoutPins(t, context.Background(), reader(urls)), base + readers[i].suffix
	}
	for i, r := range readers {
		prefix := r.service + " " + r.kind + ": IllegalStateException: "
		t.Run(r.service, func(t *testing.T) {
			t.Run("the url is the base plus the suffix", func(t *testing.T) {
				p, address := read(t, i, serve(t, good[i]).URL+"/"+strings.TrimPrefix(r.service, "qits-")+"/api")
				if !p.Complete() {
					t.Fatal(p.WhyIncomplete())
				}
				equal(t, "url", p.Sources[i].URL, address)
			})
			for _, status := range []int{503, 500, 401, 404, 204, 302} {
				t.Run("status "+http.StatusText(status), func(t *testing.T) {
					p, address := read(t, i, answer(t, status, `{"message":"inventory is empty"}`).URL)
					equal(t, "failures", p.Failures, []string{prefix + r.service + " answered " + count(status) + " for " + address})
					equal(t, "answered", p.Sources[i].Answered, false)
					for j := range readers {
						if j != i && !p.Sources[j].Answered {
							t.Errorf("%s did not answer: %s", readers[j].service, p.Sources[j].Outcome)
						}
					}
				})
			}
			t.Run("a closed port", func(t *testing.T) {
				p, address := read(t, i, closed+"/api")
				equal(t, "failures", len(p.Failures), 1)
				want := prefix + r.service + " unreachable at " + address + ": "
				if !strings.HasPrefix(p.Failures[0], want) || !strings.Contains(p.Failures[0], "connection refused") {
					t.Errorf("the failure is %q, want %q and the refused connection", p.Failures[0], want)
				}
			})
			t.Run("a body that is not JSON", func(t *testing.T) {
				p, address := read(t, i, serve(t, "<html>upstream down</html>").URL)
				equal(t, "failures", len(p.Failures), 1)
				want := prefix + r.service + " unreachable at " + address + ": "
				if !strings.HasPrefix(p.Failures[0], want) {
					t.Errorf("the failure is %q, want it to start with %q", p.Failures[0], want)
				}
			})
			for name, body := range map[string]string{"an empty body": "", "an array": "[]", "a string": `"pins"`, "null": "null"} {
				t.Run(name, func(t *testing.T) {
					p, address := read(t, i, serve(t, body).URL)
					equal(t, "failures", p.Failures, []string{prefix + r.service + " answered a non-object body for " + address})
				})
			}
		})
	}
}

// A read that outlasts the source's timeout fails that source; a cancelled
// run reads as interrupted.
func TestAReadIsBoundedByTheSourcesTimeout(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)

	s := settings.Defaults("example.org")
	fast := settings.PinSource{BaseURL: slow.URL, Timeout: 50 * time.Millisecond}
	s.Deployments, s.Maintenance, s.Workspaces, s.Projects = fast, fast, fast, fast
	r := NewReader(&app.Deps{}, s)

	started := time.Now()
	p := readWithoutPins(t, context.Background(), r)
	if took := time.Since(started); took > 3*time.Second {
		t.Errorf("four reads with a 50 ms limit took %s", took)
	}
	equal(t, "failures", len(p.Failures), 4)
	want := "qits-platform-maintenance dependency pins: IllegalStateException: qits-platform-maintenance unreachable at " + slow.URL + "/pins: "
	if !strings.HasPrefix(p.Failures[1], want) || !strings.Contains(p.Failures[1], "deadline exceeded") {
		t.Errorf("the failure is %q, want %q and the deadline", p.Failures[1], want)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	p = readWithoutPins(t, cancelled, r)
	equal(t, "an interrupted read", p.Failures[1], "qits-platform-maintenance dependency pins: IllegalStateException: interrupted while reading "+slow.URL+"/pins")
}

// Every source is asked, so one outage never hides another.
func TestEverySourceIsAskedSoOneOutageNeverHidesAnother(t *testing.T) {
	var urls [4]string
	var stubs []*stub
	for i := range urls {
		s := answer(t, http.StatusServiceUnavailable, "down")
		stubs, urls[i] = append(stubs, s), s.URL
	}
	p := readWithoutPins(t, context.Background(), reader(urls))
	equal(t, "failures", len(p.Failures), 4)
	for i, s := range stubs {
		equal(t, "source "+count(i)+" was asked once", len(s.authorizations), 1)
	}
}

// MaintenanceHttpDependencyPinsTest.everyEcosystemsCoordinateIsReadOffTheResponseShape,
// theRepositoriesArrayIsProvenanceAndIsReadPastRatherThanIntoTheKeepSet,
// aDaemonPinParsesBecauseTheDaemonsStoreIsHostedHereToo, aGoPinParsesBeforeMaintenanceSendsIt
func TestMaintenanceReadsEveryEcosystem(t *testing.T) {
	cases := []struct {
		name, doc string
		want      map[string][]string
	}{
		{"the response shape", `{"generatedAt":"2026-09-04T20:00:00Z",
		  "repositories":[{"name":"qits-githost-service","status":"OK","lastScanAt":"…","headSha":"…"}],
		  "pins":[
		    {"ecosystem":"maven","name":"eu.wohlben.qits:qits-blobstore","version":"2026.903.85122","repository":"qits-githost-service","manifestPath":"pom.xml"},
		    {"ecosystem":"npm","name":"@qits/ui-components","version":"2026.902.204627","repository":"qits-spa-home","manifestPath":"package.json"},
		    {"ecosystem":"docker","name":"qits/workspace-base","version":"2026.902.143920","repository":"qits-workspace-daemon","manifestPath":"docker/Dockerfile"}]}`,
			map[string][]string{"maven": {"eu.wohlben.qits:qits-blobstore:2026.903.85122"}, "npm": {"@qits/ui-components@2026.902.204627"},
				"docker": {"qits/workspace-base:2026.902.143920"}}},
		{"no repositories member", `{"pins":[{"ecosystem":"npm","name":"@qits/ui","version":"1.0.0"}]}`,
			map[string][]string{"npm": {"@qits/ui@1.0.0"}}},
		{"repositories null", `{"repositories":null,"pins":[{"ecosystem":"npm","name":"@qits/ui","version":"1.0.0"}]}`,
			map[string][]string{"npm": {"@qits/ui@1.0.0"}}},
		{"a daemon pin", `{"pins":[{"ecosystem":"daemon","name":"qits-platform-access-cli","version":"2026.917.65806",
		  "repository":"qits-platform-access-cli","manifestPath":"pom.xml","via":"eu.wohlben.qits:qits-platform-access-cli-binary"}]}`,
			map[string][]string{"daemon": {"qits-platform-access-cli@2026.917.65806"}}},
		{"a go pin", `{"pins":[{"ecosystem":"go","name":"qits.example.org/access-client","version":"v0.20261204.81632",
		  "repository":"qits-network-access-service","manifestPath":"go.mod"}]}`,
			map[string][]string{"go": {"qits.example.org/access-client@v0.20261204.81632"}}},
		// qits-4176: the apk store files the pins of its Android packages.
		{"an apk pin", `{"pins":[{"ecosystem":"apk","name":"qits-landing-kotlinapp","version":"2026.1218.1",
		  "repository":"qits-landing-kotlinapp","manifestPath":".config/qits/release.yml"}]}`,
			map[string][]string{"apk": {"qits-landing-kotlinapp@2026.1218.1"}}},
		{"members are trimmed", `{"pins":[{"ecosystem":" npm ","name":" @qits/ui","version":"1.0.0 "}]}`,
			map[string][]string{"npm": {"@qits/ui@1.0.0"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := answering()
			d.dependencies = c.doc
			bothWays(t, d, func(t *testing.T, p *Pins, prefix string) {
				if !p.Complete() {
					t.Fatal(p.WhyIncomplete())
				}
				var keeps []string
				for name, set := range map[string]Set{"maven": p.MavenDependencies, "npm": p.NpmDependencies, "docker": p.ManifestImages,
					"daemon": p.DaemonDependencies, "go": p.GoDependencies, "apk": p.ApkDependencies} {
					want := c.want[name]
					if want == nil {
						want = []string{}
					}
					equal(t, name, members(set), want)
					keeps = append(keeps, want...)
				}
				sort.Strings(keeps)
				equal(t, "keeps", source(t, p, prefix+"qits-platform-maintenance").Keeps, keeps)
			})
		})
	}
}

// WorkspacesHttpLaunchPinsTest.everyImageAStartWouldPullIsReadWithTheKindOfStartAsProvenance,
// aRowWithNoLaunchesIsStillAPin, anEmptyPinsArrayIsAnAnswerAndPinsNothing;
// ProjectsHttpLaunchPinsTest.theAgentAndRefinementImagesAreReadAndAnImageMayBeSharedWithWorkspaces,
// anEmptyPinsArrayIsAnAnswerAndPinsNothing
func TestLaunchPinsAreRead(t *testing.T) {
	cases := []struct {
		name, doc string
		want      []string
	}{
		{"two images", workspaceLaunchesDoc, []string{"qits/workspace-editor:2026.904.100239", "qits/workspace:2026.903.120000"}},
		{"a row with no launches", `{"pins":[{"image":"qits/workspace","version":"1"}]}`, []string{"qits/workspace:1"}},
		{"an empty array", noPins, []string{}},
		{"an image both services start", `{"generatedAt":"2026-09-05T06:00:00Z","pins":[
		  {"image":"qits/project-agent","version":"2026.903.090000","launches":"agent"},
		  {"image":"qits/workspace","version":"2026.903.120000","launches":"refinement"}]}`,
			[]string{"qits/project-agent:2026.903.090000", "qits/workspace:2026.903.120000"}},
		{"two kinds of start pulling one image are one keep", `{"pins":[
		  {"image":"qits/workspace","version":"1","launches":"workspace"},{"image":"qits/workspace","version":"1","launches":"editor"}]}`,
			[]string{"qits/workspace:1"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := answering()
			d.workspaceLaunches, d.projectLaunches = c.doc, c.doc
			bothWays(t, d, func(t *testing.T, p *Pins, prefix string) {
				if !p.Complete() {
					t.Fatal(p.WhyIncomplete())
				}
				equal(t, "workspace set", members(p.WorkspaceLaunchImages), c.want)
				equal(t, "project set", members(p.ProjectLaunchImages), c.want)
				equal(t, "workspace keeps", source(t, p, prefix+"qits-workspaces").Keeps, c.want)
				equal(t, "project keeps", source(t, p, prefix+"qits-projects").Keeps, c.want)
			})
		})
	}
}

// PinSourceBearerTest.everyReaderPresentsTheBearerItIsGiven,
// aBearerWithNoTokenSendsNoHeaderRatherThanAnEmptyOne
func TestEveryReaderPresentsTheBearer(t *testing.T) {
	cases := []struct {
		name   string
		tokens app.TokenSource
		want   string
	}{
		{"a token", staticToken("minted-token"), "Bearer minted-token"},
		{"no token source", nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var urls [4]string
			var stubs []*stub
			for i := range urls {
				s := serve(t, "{}")
				stubs, urls[i] = append(stubs, s), s.URL
			}
			readerWith(c.tokens, urls).Read(context.Background(), nil)
			for i, s := range stubs {
				equal(t, "source "+count(i), s.authorizations, []string{c.want})
			}
		})
	}
	// A token source that cannot give a token fails the read: no request
	// goes out, and the source is unanswered.
	t.Run("a token source that fails", func(t *testing.T) {
		s := serve(t, oneDeployment)
		p := readWithoutPins(t, context.Background(), readerWith(noToken{}, [4]string{s.URL, s.URL, s.URL, s.URL}))
		equal(t, "failures", len(p.Failures), 4)
		contains(t, p.Failures[0], "qits-platform-deployments unreachable at "+s.URL+"/pins: ", "the idp is out of reach")
		equal(t, "requests", len(s.authorizations), 0)
	})
}

// The bearer goes to the configured sources only: a redirect is not
// followed, so no other host ever sees it.
func TestARedirectIsNotFollowed(t *testing.T) {
	elsewhere := serve(t, oneDeployment)
	redirect := httptest.NewServer(http.RedirectHandler(elsewhere.URL+"/pins", http.StatusFound))
	defer redirect.Close()
	good := []string{oneDeployment, oneDependency, noPins, noPins}
	var urls [4]string
	for i := range urls {
		urls[i] = serve(t, good[i]).URL
	}
	urls[0] = redirect.URL
	p := readWithoutPins(t, context.Background(), readerWith(staticToken("minted-token"), urls))
	equal(t, "failures", p.Failures, []string{
		"qits-platform-deployments deployment pins: IllegalStateException: qits-platform-deployments answered 302 for " + redirect.URL + "/pins"})
	equal(t, "requests to the redirect's target", len(elsewhere.authorizations), 0)
}

// readAt is the clock when the read began, tookMillis the clock's difference.
func TestReadAtAndTookMillisComeFromTheClock(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { now = now.Add(7 * time.Millisecond); return now }
	p := NewReader(&app.Deps{Now: clock}, settings.Defaults("example.org")).Read(context.Background(), all().supplied())
	for i, s := range p.Sources {
		equal(t, "readAt", s.ReadAt, time.Date(2026, 1, 1, 0, 0, 0, int(time.Duration(2*i+1)*7*time.Millisecond), time.UTC))
		equal(t, "tookMillis", s.TookMillis, int64(7))
	}
}

// The wire form of a source: the field order and names of GcPinSource.
func TestSourceJSON(t *testing.T) {
	p := NewReader(&app.Deps{Now: func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }}, settings.Defaults("example.org")).
		Read(context.Background(), &Supplied{})
	got, err := json.Marshal(p.Sources[2])
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "json", string(got), `{"source":"supplied: qits-workspaces","url":"","answered":false,`+
		`"outcome":"supplied: qits-workspaces launch pins: IllegalStateException: no 'workspaceLaunches' document was supplied, so this source is unanswered",`+
		`"readAt":"2026-01-01T00:00:00Z","tookMillis":0,"pinCount":0,"keeps":[]}`)
}

// --- the golden masters ---------------------------------------------------------------------------

// The recorded answers of the Java service for supplied pins: the request
// bodies of golden-masters/index.json go through ParseSupplied and Read, and
// the sources and the failure sentence must be the recorded ones.
func TestTheGoldenMastersOfSuppliedPins(t *testing.T) {
	root := filepath.Join("..", "..", "..", "golden-masters")
	raw, err := os.ReadFile(filepath.Join(root, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		States []struct {
			Name       string `json:"name"`
			Operations []struct {
				OperationID string          `json:"operationId"`
				Body        json.RawMessage `json:"body"`
				File        string          `json:"file"`
			} `json:"operations"`
		} `json:"states"`
	}
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	type recorded struct {
		Aborted     *string  `json:"aborted"`
		PinFailures []string `json:"pinFailures"`
		Pins        []struct {
			Source   string   `json:"source"`
			URL      string   `json:"url"`
			Answered bool     `json:"answered"`
			Outcome  string   `json:"outcome"`
			Keeps    []string `json:"keeps"`
		} `json:"pins"`
	}
	want := map[string]bool{
		"a-registry-with-unpinned-identities/planGcWithSuppliedPins.json": true,
		"a-registry-with-unpinned-identities/sweepGc.json":                true,
		"a-registry-handed-a-pin-it-cannot-file/sweepGc.json":             true,
	}
	for _, state := range index.States {
		for _, op := range state.Operations {
			if !want[op.File] {
				continue
			}
			delete(want, op.File)
			t.Run(op.File, func(t *testing.T) {
				answer, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(op.File)))
				if err != nil {
					t.Fatal(err)
				}
				var rec recorded
				if err := json.Unmarshal(answer, &rec); err != nil {
					t.Fatal(err)
				}
				supplied, err := ParseSupplied(op.Body)
				if err != nil || supplied == nil {
					t.Fatalf("the recorded request body: %v, %v", supplied, err)
				}
				p := reader([4]string{closed, closed, closed, closed}).Read(context.Background(), supplied)
				equal(t, "sources", len(p.Sources), len(rec.Pins))
				for i, r := range rec.Pins {
					got := p.Sources[i]
					equal(t, r.Source+": source", got.Source, r.Source)
					equal(t, r.Source+": url", got.URL, r.URL)
					equal(t, r.Source+": answered", got.Answered, r.Answered)
					equal(t, r.Source+": outcome", got.Outcome, r.Outcome)
					equal(t, r.Source+": keeps", got.Keeps, r.Keeps)
				}
				switch {
				case rec.Aborted != nil:
					// GcSweepExecutor: the prefix, then GcPins.whyIncomplete.
					equal(t, "aborted", "the run was aborted before anything was deleted: "+p.WhyIncomplete(), *rec.Aborted)
				case rec.PinFailures != nil:
					equal(t, "pinFailures", p.Failures, rec.PinFailures)
				default:
					equal(t, "failures", p.Failures, []string{})
				}
			})
		}
	}
	for file := range want {
		t.Errorf("golden-masters/index.json does not name %s", file)
	}
}

// qits-4786: qits-system's runner image pins (GET /system/api/pins). Every
// pin is one "<repository>/<image>:<tag>" keep, whether a target is pinned
// to it, runs it or it is the service pin; targets and service are counted
// for the report and decide nothing.
func TestRunnerImagePinsAreRead(t *testing.T) {
	cases := []struct {
		name, doc, outcome string
		want               []string
	}{
		{"a target pin and the service pin", runnerImagesDoc,
			"2 runner image pins over 2 coordinates (1 target, 1 service) — what a runner is pinned to or runs",
			[]string{"qits/qits-system-runner-go:2026.1222.191349", "qits/qits-system-runner:2026.1222.221317"}},
		{"no targets and no service members", `{"pins":[{"image":"qits/qits-system-runner-go","version":"2026.1222.203357"}]}`,
			"1 runner image pins over 1 coordinates (0 target, 0 service) — what a runner is pinned to or runs",
			[]string{"qits/qits-system-runner-go:2026.1222.203357"}},
		{"a pinned and a running version of one image, and one twice", `{"pins":[
		  {"image":"qits/qits-system-runner-go","version":"2026.1222.191349","targets":[{"name":"qits-laptop","reason":"PINNED"}]},
		  {"image":"qits/qits-system-runner-go","version":"2026.1222.200444","targets":[{"name":"ws-proof","reason":"RUNNING"},{"name":"offline","reason":"RUNNING"}]},
		  {"image":"qits/qits-system-runner-go","version":"2026.1222.191349","targets":[{"name":"ws-proof","reason":"PINNED"}]}]}`,
			"3 runner image pins over 2 coordinates (4 target, 0 service) — what a runner is pinned to or runs",
			[]string{"qits/qits-system-runner-go:2026.1222.191349", "qits/qits-system-runner-go:2026.1222.200444"}},
		{"members are trimmed", `{"pins":[{"image":" qits/qits-system-runner-go ","version":" 1 "}]}`,
			"1 runner image pins over 1 coordinates (0 target, 0 service) — what a runner is pinned to or runs",
			[]string{"qits/qits-system-runner-go:1"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := answering()
			d.runnerImages = c.doc
			onlySupplied(t, d, func(t *testing.T, p *Pins, prefix string) {
				if !p.Complete() {
					t.Fatal(p.WhyIncomplete())
				}
				equal(t, "runner set", members(p.RunnerImages), c.want)
				r := source(t, p, prefix+"qits-system")
				equal(t, "keeps", r.Keeps, c.want)
				equal(t, "outcome", r.Outcome, c.outcome)
				for _, keep := range c.want {
					colon := strings.LastIndex(keep, ":")
					equal(t, "match "+keep, p.PinsRunnerImage(keep[:colon], keep[colon+1:]), ByRunnerImage)
				}
				equal(t, "a match is exact: the bare image name", p.PinsRunnerImage("qits-system-runner-go", "2026.1222.191349"), "")
				equal(t, "no launch set gets it", len(p.WorkspaceLaunchImages)+len(p.ProjectLaunchImages), 0)
			})
		})
	}
}

// qits-5448: the images in use by digest come with the runner images. An orchestrator from before them
// sends none.
func TestDigestsInUseAreRead(t *testing.T) {
	a, b := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	d := answering()
	d.runnerImages = `{"pins":[{"image":"qits/workspace","version":"1"}],"digests":[
	  {"image":"qits/workspace","digest":"` + b + `","targets":["lab"]},
	  {"image":"qits/build-images/release-tools","digest":"` + a + `"},
	  {"image":"qits/workspace","digest":"` + b + `"}]}`
	onlySupplied(t, d, func(t *testing.T, p *Pins, prefix string) {
		if !p.Complete() {
			t.Fatal(p.WhyIncomplete())
		}
		equal(t, "digests", members(p.DigestsInUse), []string{"qits/build-images/release-tools@" + a, "qits/workspace@" + b})
		equal(t, "tags", members(p.RunnerImages), []string{"qits/workspace:1"})
		equal(t, "match", p.PinsDigest("qits/workspace", b), ByDigestInUse)
		equal(t, "another image", p.PinsDigest("qits/workspace", a), "")
		r := source(t, p, prefix+"qits-system")
		equal(t, "keeps", r.Keeps, []string{"qits/workspace:1", "qits/build-images/release-tools@" + a, "qits/workspace@" + b})
		equal(t, "pins", r.PinCount, 4)
		equal(t, "outcome", r.Outcome, "1 runner image pins over 1 coordinates (0 target, 0 service) — what a runner is pinned to or runs; and 2 digests that containers on the targets use")
	})

	for name, digests := range map[string]string{
		"no array":        `{}`,
		"no image":        `[{"digest":"` + a + `"}]`,
		"no digest":       `[{"image":"qits/workspace"}]`,
		"a short digest":  `[{"image":"qits/workspace","digest":"sha256:abc"}]`,
		"a registry host": `[{"image":"registry.qits.example.org/qits/workspace","digest":"` + a + `"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			d.runnerImages = `{"pins":[{"image":"qits/workspace","version":"1"}],"digests":` + digests + `}`
			onlySupplied(t, d, func(t *testing.T, p *Pins, _ string) {
				equal(t, "complete", p.Complete(), false)
				equal(t, "nothing half-folded", len(p.RunnerImages)+len(p.DigestsInUse), 0)
			})
		})
	}
}
