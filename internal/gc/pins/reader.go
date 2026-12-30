package pins

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// connectTimeout is the limit for opening a connection to a pin source.
const connectTimeout = 2 * time.Second

// maxAnswer bounds one answer. The largest real one (every manifest
// reference of the platform) is far below it.
const maxAnswer = 64 << 20

// dialer is the connection layer under every reader: the default transport
// with the 2 s limit for opening a connection. One for the process, so a
// reader built per run opens no connection pool of its own.
var dialer = sync.OnceValue(func() http.RoundTripper {
	base := &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true, IdleConnTimeout: 90 * time.Second}
	if shared, ok := http.DefaultTransport.(*http.Transport); ok {
		base = shared.Clone()
	}
	base.DialContext = (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext
	return base
})

// Reader reads the pins of one run (GcPinSources). It holds no state of a
// run: one per service instance or one per run, both are fine.
type Reader struct {
	client   *http.Client
	settings settings.Settings
	clock    func() time.Time
}

// NewReader builds the reader of one service instance.
//
// The four HTTP reads go through the platform's outbound transport (httpx):
// it adds the platform headers and the service's own bearer from d.Tokens.
// With no token source the request has no Authorization header; the edge
// then answers 401 and that source fails the run closed.
//
// The transport sends the bearer only to https hosts under the platform
// domain and to the origins of the four configured base URLs. A base URL is
// the operator's setting and names a platform service, so its origin may get
// the bearer (the Java service sends it to whatever is configured).
//
// A redirect is not followed, as in the Java client: the answer is then a
// status that is not 200, which fails the source.
func NewReader(d *app.Deps, s settings.Settings) *Reader {
	transport := &httpx.Transport{Base: dialer()}
	if d.Tokens != nil {
		transport.Tokens = d.Tokens
	}
	for _, source := range []settings.PinSource{s.Deployments, s.Maintenance, s.Workspaces, s.Projects} {
		if u, err := url.Parse(source.BaseURL); err == nil && u.Host != "" {
			transport.AllowedHosts = append(transport.AllowedHosts, u.Scheme+"://"+u.Host)
		}
	}
	return &Reader{
		client: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		settings: s,
		clock:    d.Clock,
	}
}

// origin is one source as the fold sees it: its name in the report, the URL
// read (empty when supplied), and how to get its document. where is what a
// parser's sentence names: the URL, or "the supplied document".
type origin struct {
	name, url, where string
	document         func() (any, error)
}

// Read reads the pins once: from supplied when it is not nil, else over HTTP.
// The two never mix: with supplied documents no HTTP read runs, and a
// missing member is a failed source. The baselines are the exception: they
// are optional, and only a request brings them.
//
// Without supplied documents the answer is never complete (qits-6007): only a
// request names the images in use on the nodes, so that source has failed
// before anything is read. Such a run reports what the other four say and
// deletes nothing.
//
// Read never fails. A source that did not answer is in Pins.Failures and in
// its Source entry (Answered false), and its keep sets are empty. All
// sources are always asked, in the order deployments, maintenance,
// workspaces, projects, and the images in use: a run that stopped at the first failure
// would hide the others.
func (r *Reader) Read(ctx context.Context, supplied *Supplied) *Pins {
	fetched := func(service string, source settings.PinSource, suffix string) origin {
		address := source.BaseURL + suffix
		return origin{name: service, url: address, where: address, document: func() (any, error) {
			return r.get(ctx, service, address, source.Timeout)
		}}
	}
	given := func(service string, raw []byte, member string) origin {
		return origin{name: suppliedPrefix + service, where: suppliedOrigin, document: func() (any, error) {
			return supplied.document(raw, member)
		}}
	}
	var deployments, maintenance, workspaces, projects, system origin
	if supplied == nil {
		deployments = fetched(serviceDeployments, r.settings.Deployments, "/pins")
		maintenance = fetched(serviceMaintenance, r.settings.Maintenance, "/pins")
		workspaces = fetched(serviceWorkspaces, r.settings.Workspaces, "/pins")
		projects = fetched(serviceProjects, r.settings.Projects, "/pins")
	} else {
		deployments = given(serviceDeployments, supplied.Deployments, "deployments")
		maintenance = given(serviceMaintenance, supplied.Dependencies, "dependencies")
		workspaces = given(serviceWorkspaces, supplied.WorkspaceLaunches, "workspaceLaunches")
		projects = given(serviceProjects, supplied.ProjectLaunches, "projectLaunches")
		system = given(serviceSystem, supplied.RunnerImages, "runnerImages")
	}

	p := None()
	// Each fold fills p only after its whole document was read, so a source
	// that fails leaves none of its keeps behind.
	r.fold(p, deployments, "deployment pins", func(doc any) (string, int, []string, error) {
		pins, err := parseDeployments(doc, deployments.where)
		if err == nil {
			err = refuseEmpty(len(pins), "deployment")
		}
		if err != nil {
			return "", 0, nil, err
		}
		keeps := Set{}
		for _, pin := range pins {
			tags := p.Deployments[pin.application]
			if tags == nil {
				tags = Set{}
				p.Deployments[pin.application] = tags
			}
			for _, sha := range pin.shas {
				tags.Add(sha)
				keeps.Add(pin.application + ":" + sha)
			}
		}
		return count(len(pins)) + " application pins over " + count(len(keeps)) +
			" image shas — what is serving, and what a rollback would restore", len(pins), sorted(keeps), nil
	})

	r.foldDependencies(p, maintenance)

	// The two launch sources: the same fold twice, into two sets, so a
	// report can say which service saved a tag.
	launches := func(o origin, service string, images Set, start string) {
		r.fold(p, o, "launch pins", func(doc any) (string, int, []string, error) {
			pins, err := parseLaunches(doc, service, o.where)
			if err != nil {
				return "", 0, nil, err
			}
			for _, pin := range pins {
				images.Add(pin.image + ":" + pin.version)
			}
			return count(len(pins)) + " launch images over " + count(len(images)) + " coordinates — what " + start +
				" would pull TODAY", len(pins), sorted(images), nil
		})
	}
	launches(workspaces, serviceWorkspaces, p.WorkspaceLaunchImages, "a workspace or editor start")
	launches(projects, serviceProjects, p.ProjectLaunchImages, "an agent or refinement start")

	// The runner images (qits-4786): what a target is pinned to or runs,
	// connected or not. May be empty: a fleet with no target pins nothing.
	runnerImages := func(doc any) (string, int, []string, error) {
		pins, err := parseRunnerImages(doc, system.where)
		if err != nil {
			return "", 0, nil, err
		}
		digests, err := parseDigestsInUse(doc)
		if err != nil {
			return "", 0, nil, err
		}
		targets, service := 0, 0
		for _, pin := range pins {
			p.RunnerImages.Add(pin.image + ":" + pin.version)
			targets += pin.targets
			if pin.service {
				service++
			}
		}
		outcome := count(len(pins)) + " runner image pins over " + count(len(p.RunnerImages)) + " coordinates (" +
			count(targets) + " target, " + count(service) + " service) — what a runner is pinned to or runs"
		for _, digest := range digests {
			p.DigestsInUse.Add(digest)
		}
		if len(digests) > 0 {
			outcome += "; and " + count(len(p.DigestsInUse)) + " digests that containers on the targets use"
		}
		return outcome, len(pins) + len(digests), append(sorted(p.RunnerImages), sorted(p.DigestsInUse)...), nil
	}
	if supplied == nil {
		// Never leave this source out: it is what makes such a run delete nothing.
		r.foldNodeImages(p, origin{name: serviceNodes, document: func() (any, error) { return nil, errOnlySupplied }})
		return p
	}
	// A caller that sends the images of the nodes may leave out the runner
	// images (qits-5958). Without both, nobody said what is in use.
	if supplied.RunnerImages != nil || supplied.NodeImages == nil {
		r.fold(p, system, "runner image pins", runnerImages)
	}
	if supplied.NodeImages != nil {
		r.foldNodeImages(p, given(serviceNodes, supplied.NodeImages, "nodeImages"))
	}

	// The baselines come with the request or not at all: no HTTP read here
	// asks the git host.
	if supplied.Baselines != nil {
		r.readBaselines(p, supplied.Baselines)
	}
	return p
}

// errOnlySupplied is why a run without supplied documents deletes nothing.
var errOnlySupplied = errors.New("only a request names the images in use on the nodes (the member 'nodeImages' of 'pins')," +
	" and this one brought no pins; without them nothing is deleted")

// foldNodeImages folds the images of the nodes (qits-5958). They only come
// with a request: no HTTP read here asks nodes-control. A list without any
// image is refused: this service itself runs from one.
func (r *Reader) foldNodeImages(p *Pins, o origin) {
	r.fold(p, o, "node images", func(doc any) (string, int, []string, error) {
		pins, digests, err := parseNodeImages(doc, o.where)
		if err == nil {
			err = refuseEmpty(len(pins)+len(digests), "node image")
		}
		if err != nil {
			return "", 0, nil, err
		}
		for _, pin := range pins {
			p.NodeImages.Add(pin.image + ":" + pin.version)
		}
		for _, digest := range digests {
			p.NodeDigests.Add(digest)
		}
		return count(len(p.NodeImages)) + " images by tag and " + count(len(p.NodeDigests)) +
			" by digest — what the nodes have or are to run", len(pins) + len(digests), append(sorted(p.NodeImages), sorted(p.NodeDigests)...), nil
	})
}

// ReadDependencies reads the maintenance source alone, over HTTP: every
// internal artifact version a repository's main, a release not yet on main,
// or a deployed or rollback release still pins (qits-3832). The application
// purge asks it, so a decommission never removes a version something still
// builds against. Like Read it never fails: a source that did not answer is
// in Failures.
func (r *Reader) ReadDependencies(ctx context.Context) *Pins {
	address := r.settings.Maintenance.BaseURL + "/pins"
	p := None()
	r.foldDependencies(p, origin{name: serviceMaintenance, url: address, where: address, document: func() (any, error) {
		return r.get(ctx, serviceMaintenance, address, r.settings.Maintenance.Timeout)
	}})
	return p
}

// foldDependencies folds the maintenance source's answer into p's
// dependency sets.
func (r *Reader) foldDependencies(p *Pins, o origin) {
	r.fold(p, o, "dependency pins", func(doc any) (string, int, []string, error) {
		pins, err := parseDependencies(doc, o.where)
		if err == nil {
			err = refuseEmpty(len(pins), "dependency")
		}
		if err != nil {
			return "", 0, nil, err
		}
		keeps := Set{}
		for _, pin := range pins {
			// The coordinate is spelled as the type's adapter spells its
			// identities, so the match is an equality.
			set, coordinate := p.MavenDependencies, pin.name+":"+pin.version
			switch pin.ecosystem {
			case "npm":
				set, coordinate = p.NpmDependencies, pin.name+"@"+pin.version
			case "docker":
				set = p.ManifestImages
			case "go":
				set, coordinate = p.GoDependencies, pin.name+"@"+pin.version
			case "daemon":
				set, coordinate = p.DaemonDependencies, pin.name+"@"+pin.version
			case "apk":
				set, coordinate = p.ApkDependencies, pin.name+"@"+pin.version
			}
			set.Add(coordinate)
			keeps.Add(coordinate)
		}
		return count(len(pins)) + " manifest references over " + count(len(keeps)) + " coordinates (" +
			count(len(p.MavenDependencies)) + " maven, " + count(len(p.NpmDependencies)) + " npm, " +
			count(len(p.ManifestImages)) + " docker, " + count(len(p.DaemonDependencies)) + " daemon, " +
			count(len(p.GoDependencies)) + " go) — what repositories on main still build against", len(pins), sorted(keeps), nil
	})
}

// fold reads one source and adds its Source entry to p. into parses the
// document and fills p; it must fill nothing when it returns an error.
//
// The failure sentence is "<source> <kind>: IllegalStateException: <why>".
// The exception name is the Java service's and is on the wire.
func (r *Reader) fold(p *Pins, o origin, kind string, into func(doc any) (outcome string, pinCount int, keeps []string, err error)) {
	started := r.clock()
	entry := Source{Source: o.name, URL: o.url, ReadAt: started, Keeps: []string{}}
	doc, err := o.document()
	if err == nil {
		entry.Outcome, entry.PinCount, entry.Keeps, err = into(doc)
	}
	if err != nil {
		why := o.name + " " + kind + ": IllegalStateException: " + err.Error()
		p.Failures = append(p.Failures, why)
		entry.Outcome, entry.PinCount, entry.Keeps = why, 0, []string{}
	} else {
		entry.Answered = true
	}
	entry.TookMillis = r.clock().Sub(started).Milliseconds()
	p.Sources = append(p.Sources, entry)
}

// refuseEmpty fails an empty answer of a source that is never empty on a
// live platform (qits-1172): something always serves, and some repository
// always pins something. Read as "nothing pinned" it would condemn every
// version. The other three sources (the two launch sources and the runner images)
// may truly be empty.
func refuseEmpty(pins int, what string) error {
	if pins == 0 {
		return errors.New("answered no " + what + " pins at all, which a live platform never has; refusing it" +
			" rather than reading it as nothing pinned")
	}
	return nil
}

// get reads the JSON answer of one GET. Every error is a sentence with the
// service and the URL in it.
func (r *Reader) get(ctx context.Context, service, address string, timeout time.Duration) (any, error) {
	unreachable := func(err error) error {
		if errors.Is(ctx.Err(), context.Canceled) {
			return errors.New("interrupted while reading " + address)
		}
		return fmt.Errorf("%s unreachable at %s: %v", service, address, err)
	}
	limited, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(limited, http.MethodGet, address, nil)
	if err != nil {
		return nil, unreachable(err)
	}
	res, err := r.client.Do(req)
	if err != nil {
		return nil, unreachable(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %d for %s", service, res.StatusCode, address)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err != nil {
		return nil, unreachable(err)
	}
	if len(body) > maxAnswer {
		return nil, unreachable(fmt.Errorf("the answer is larger than %d bytes", maxAnswer))
	}
	doc, err := decode(body)
	if err != nil {
		return nil, unreachable(err)
	}
	return doc, nil
}

func count(n int) string { return strconv.Itoa(n) }

// sorted is the set in order; never nil.
func sorted(s Set) []string {
	list := make([]string, 0, len(s))
	for v := range s {
		list = append(list, v)
	}
	sort.Strings(list)
	return list
}
