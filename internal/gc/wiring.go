package gc

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/apkgc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/daemonsgc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/docsgc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/gogc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/mavengc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/npmgc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/ocigc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/sbomgc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
)

// strategiesOf builds the eleven strategies of one run: the eight types on the
// one engine, the test baselines, which go by the git host's pins, and the two CI
// types that keep everything. The
// names are the Java class names (apk-packages, qits-4176, has none in Java);
// reports carry them.
func strategiesOf(d *app.Deps, s settings.Settings) []strategy {
	bind := func(adapter engine.Adapter, className, note string) strategy {
		return own{adapter: adapter, className: className, caption: note, settings: s, now: d.Clock}
	}
	return append(ciStrategies(d, s),
		bind(daemonsgc.New(d, s), daemonsgc.Strategy, daemonsgc.Note),
		bind(docsgc.New(d, s), docsgc.Strategy, docsgc.Note),
		bind(gogc.New(d, s), gogc.Strategy, gogc.Note),
		bind(mavengc.New(d, s), mavengc.Strategy, mavengc.Note),
		bind(npmgc.New(d, s), npmgc.Strategy, npmgc.Note),
		bind(ocigc.New(d, s), ocigc.Strategy, ocigc.Note),
		bind(sbomgc.New(d, s), sbomgc.Strategy, sbomgc.Note),
		bind(apkgc.New(d, s), apkgc.Strategy, apkgc.Note),
	)
}
