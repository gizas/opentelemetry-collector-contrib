// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package prometheusremotewrite

import (
	"fmt"
	"log"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/cespare/xxhash/v2"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/prompb"
	prom "github.com/prometheus/prometheus/storage/remote/otlptranslator/prometheusremotewrite"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	conventions "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.uber.org/multierr"

	"github.com/prometheus/otlptranslator"
)

// Prototypes below are benchmark-only. They are not wired into FromMetrics.
// Each one must emit the same series as FromMetrics; TestPrototypeMatchesFromMetrics checks that.
//
// Repeated-resource shape is the input after resource_constant_labels: many resource
// attributes copied onto every datapoint, plus a few point attributes.
// High-cardinality shape keeps only the service.* resource attributes and puts many
// datapoint attributes on every point. Names repeat across points; values do not.
// A base-label cache should barely help that shape. A sanitized-name cache still can.

const (
	benchMetrics = 6
	benchPoints  = 48
)

func benchSettings() Settings {
	return Settings{
		ExternalLabels:    map[string]string{"cluster": "bench-east"},
		AddMetricSuffixes: true,
	}
}

func BenchmarkFromMetricsLabelReuse(b *testing.B) {
	settings := benchSettings()
	shapes := []struct {
		name string
		md   pmetric.Metrics
	}{
		{name: "repeated_resource", md: repeatedResourceMetrics()},
		{name: "highcard", md: highCardMetrics()},
	}
	modes := []struct {
		name string
		opt  protoOptions
	}{
		{name: "baseline"},
		{name: "cached_base", opt: protoOptions{cacheBase: true}},
		{name: "presorted", opt: protoOptions{presort: true}},
		{name: "name_cache", opt: protoOptions{nameCache: true}},
		{name: "cached_base_presorted", opt: protoOptions{cacheBase: true, presort: true}},
	}

	var sink int
	for _, shape := range shapes {
		for _, mode := range modes {
			b.Run(shape.name+"/"+mode.name, func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					out, err := convertForBench(shape.md, settings, mode.opt)
					if err != nil {
						b.Fatal(err)
					}
					sink += len(out)
				}
			})
		}
	}
	if sink == 0 {
		b.Fatal("benchmark produced no series")
	}
}

func TestPrototypeMatchesFromMetrics(t *testing.T) {
	settings := benchSettings()
	cases := []struct {
		name string
		md   pmetric.Metrics
	}{
		{name: "repeated_resource", md: repeatedResourceMetrics()},
		{name: "highcard", md: highCardMetrics()},
		{name: "collision", md: collisionMetrics()},
	}
	modes := []protoOptions{
		{cacheBase: true},
		{presort: true},
		{nameCache: true},
		{cacheBase: true, presort: true},
		{cacheBase: true, nameCache: true},
		{cacheBase: true, presort: true, nameCache: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, err := FromMetrics(tc.md, settings)
			require.NoError(t, err)
			wantLines := canonicalSeries(want)
			require.NotEmpty(t, wantLines)
			for _, mode := range modes {
				t.Run(mode.String(), func(t *testing.T) {
					got, err := convertForBench(tc.md, settings, mode)
					require.NoError(t, err)
					require.Equal(t, wantLines, canonicalSeries(got))
				})
			}
		})
	}
}

func TestHashSortedMatchesSignature(t *testing.T) {
	labels := []prompb.Label{
		{Name: "b", Value: "2"},
		{Name: "a", Value: "1"},
		{Name: "__name__", Value: "up"},
	}
	sorted := append([]prompb.Label(nil), labels...)
	sort.Sort(ByLabelName(sorted))
	require.Equal(t, timeSeriesSignature(append([]prompb.Label(nil), sorted...)), hashSortedLabels(sorted))
}

type protoOptions struct {
	cacheBase bool
	presort   bool
	nameCache bool
}

func (o protoOptions) String() string {
	if !o.cacheBase && !o.presort && !o.nameCache {
		return "baseline"
	}
	parts := make([]string, 0, 3)
	if o.cacheBase {
		parts = append(parts, "cached_base")
	}
	if o.presort {
		parts = append(parts, "presorted")
	}
	if o.nameCache {
		parts = append(parts, "name_cache")
	}
	return strings.Join(parts, "+")
}

// convertForBench runs FromMetrics when every prototype switch is off.
// Otherwise it converts gauges with the selected label-building changes and
// still uses addResourceTargetInfo for the one target_info series.
func convertForBench(md pmetric.Metrics, settings Settings, opt protoOptions) (map[string]*prompb.TimeSeries, error) {
	if !opt.cacheBase && !opt.presort && !opt.nameCache {
		return FromMetrics(md, settings)
	}

	c := newPrometheusConverter(settings)
	asm := labelAsm{namer: c.labelNamer}
	if opt.nameCache {
		asm.names = make(map[string]string)
	}
	var errs error
	rms := md.ResourceMetrics()
	for i := 0; i < rms.Len(); i++ {
		rm := rms.At(i)
		resource := rm.Resource()
		var mostRecent pcommon.Timestamp
		sms := rm.ScopeMetrics()
		for j := 0; j < sms.Len(); j++ {
			sm := sms.At(j)
			scope := sm.Scope()
			schemaURL := sm.SchemaUrl()
			var base *baseCache
			if opt.cacheBase {
				base = &baseCache{
					resource:     resource,
					scope:        scope,
					schemaURL:    schemaURL,
					disableScope: settings.DisableScopeInfo,
				}
			}
			asm.base = base
			ms := sm.Metrics()
			for k := 0; k < ms.Len(); k++ {
				metric := ms.At(k)
				mostRecent = max(mostRecent, mostRecentTimestampInMetric(metric))
				if metric.Type() != pmetric.MetricTypeGauge {
					errs = multierr.Append(errs, fmt.Errorf("benchmark prototype only converts gauges, got %s", metric.Type()))
					continue
				}
				promName, err := c.metricNamer.Build(prom.TranslatorMetricFromOtelMetric(metric))
				if err != nil {
					errs = multierr.Append(errs, err)
					continue
				}
				dps := metric.Gauge().DataPoints()
				for n := 0; n < dps.Len(); n++ {
					pt := dps.At(n)
					var labels []prompb.Label
					if opt.cacheBase || opt.nameCache {
						labels, err = asm.pointLabels(resource, pt.Attributes(), scope, schemaURL, settings.ExternalLabels, settings.DisableScopeInfo, true, model.MetricNameLabel, promName)
					} else {
						labels, err = createAttributes(resource, pt.Attributes(), scope, schemaURL, settings.ExternalLabels, nil, true, c.labelNamer, settings.DisableScopeInfo, model.MetricNameLabel, promName)
					}
					if err != nil {
						errs = multierr.Append(errs, err)
						continue
					}
					sample := gaugeSample(pt)
					if opt.presort {
						sort.Sort(ByLabelName(labels))
						c.addSamplePresorted(sample, labels)
					} else {
						c.addSample(sample, labels)
					}
				}
			}
		}
		errs = multierr.Append(errs, c.addResourceTargetInfo(resource, settings, mostRecent))
	}

	tss := c.timeSeries()
	out := make(map[string]*prompb.TimeSeries, len(tss))
	for i := range tss {
		out[strconv.Itoa(i)] = &tss[i]
	}
	return out, errs
}

func gaugeSample(pt pmetric.NumberDataPoint) *prompb.Sample {
	sample := &prompb.Sample{Timestamp: convertTimeStamp(pt.Timestamp())}
	switch pt.ValueType() {
	case pmetric.NumberDataPointValueTypeInt:
		sample.Value = float64(pt.IntValue())
	case pmetric.NumberDataPointValueTypeDouble:
		sample.Value = pt.DoubleValue()
	}
	if pt.Flags().NoRecordedValue() {
		sample.Value = math.Float64frombits(value.StaleNaN)
	}
	return sample
}

func (c *prometheusConverter) addSamplePresorted(sample *prompb.Sample, lbls []prompb.Label) *prompb.TimeSeries {
	if sample == nil || len(lbls) == 0 {
		return nil
	}
	ts, _ := c.getOrCreateTimeSeriesSorted(lbls)
	ts.Samples = append(ts.Samples, *sample)
	return ts
}

// getOrCreateTimeSeriesSorted is getOrCreateTimeSeries for a label slice that is already
// sorted by name. timeSeriesSignature would sort it again.
func (c *prometheusConverter) getOrCreateTimeSeriesSorted(lbls []prompb.Label) (*prompb.TimeSeries, bool) {
	h := hashSortedLabels(lbls)
	ts := c.unique[h]
	if ts != nil {
		if isSameMetric(ts, lbls) {
			return ts, false
		}
		for _, cTS := range c.conflicts[h] {
			if isSameMetric(cTS, lbls) {
				return cTS, false
			}
		}
		ts = &prompb.TimeSeries{Labels: lbls}
		c.conflicts[h] = append(c.conflicts[h], ts)
		return ts, true
	}
	ts = &prompb.TimeSeries{Labels: lbls}
	c.unique[h] = ts
	return ts, true
}

// hashSortedLabels is timeSeriesSignature without the sort.
func hashSortedLabels(labels []prompb.Label) uint64 {
	b := make([]byte, 0, 1024)
	for i, v := range labels {
		if len(b)+len(v.Name)+len(v.Value)+2 >= cap(b) {
			h := xxhash.New()
			_, _ = h.Write(b)
			for _, v := range labels[i:] {
				_, _ = h.WriteString(v.Name)
				_, _ = h.Write(seps)
				_, _ = h.WriteString(v.Value)
				_, _ = h.Write(seps)
			}
			return h.Sum64()
		}
		b = append(b, v.Name...)
		b = append(b, seps[0])
		b = append(b, v.Value...)
		b = append(b, seps[0])
	}
	return xxhash.Sum64(b)
}

// labelAsm builds the same labels as createAttributes.
// names caches LabelNamer.Build results for one conversion.
// base caches resource-matching datapoint labels, job/instance, and scope labels for one scope.
type labelAsm struct {
	namer otlptranslator.LabelNamer
	names map[string]string
	base  *baseCache
}

func (a *labelAsm) build(name string) (string, error) {
	if a.names != nil {
		if v, ok := a.names[name]; ok {
			return v, nil
		}
	}
	v, err := a.namer.Build(name)
	if err != nil || a.names == nil {
		return v, err
	}
	a.names[name] = v
	return v, nil
}

func (a *labelAsm) pointLabels(
	resource pcommon.Resource,
	attrs pcommon.Map,
	scope pcommon.InstrumentationScope,
	schemaURL string,
	external map[string]string,
	disableScope bool,
	logOnOverwrite bool,
	extras ...string,
) ([]prompb.Label, error) {
	if a.base != nil {
		labels, ok, err := a.base.try(a, attrs, external, logOnOverwrite, extras...)
		if err != nil || ok {
			return labels, err
		}
	}
	if a.names == nil {
		return createAttributes(resource, attrs, scope, schemaURL, external, nil, logOnOverwrite, a.namer, disableScope, extras...)
	}
	return a.slowLabels(resource, attrs, scope, schemaURL, external, nil, disableScope, logOnOverwrite, extras...)
}

func (a *labelAsm) slowLabels(
	resource pcommon.Resource,
	attrs pcommon.Map,
	scope pcommon.InstrumentationScope,
	schemaURL string,
	external map[string]string,
	ignoreAttrs []string,
	disableScope bool,
	logOnOverwrite bool,
	extras ...string,
) ([]prompb.Label, error) {
	resourceAttrs := resource.Attributes()
	serviceName, haveServiceName := resourceAttrs.Get(string(conventions.ServiceNameKey))
	instance, haveInstanceID := resourceAttrs.Get(string(conventions.ServiceInstanceIDKey))

	maxLabelCount := attrs.Len() + len(external) + len(extras)/2
	if haveServiceName {
		maxLabelCount++
	}
	if haveInstanceID {
		maxLabelCount++
	}
	if !disableScope {
		if scope.Name() != "" {
			maxLabelCount++
		}
		if scope.Version() != "" {
			maxLabelCount++
		}
		if schemaURL != "" {
			maxLabelCount++
		}
		maxLabelCount += scope.Attributes().Len()
	}

	l := make(map[string]string, maxLabelCount)
	raw := make([]prompb.Label, 0, maxLabelCount)
	for key, val := range attrs.All() {
		if slices.Contains(ignoreAttrs, key) {
			continue
		}
		strVal := val.AsString()
		if strVal == "" {
			continue
		}
		raw = append(raw, prompb.Label{Name: key, Value: strVal})
	}
	sort.Stable(ByLabelName(raw))
	for _, label := range raw {
		finalKey, err := a.build(label.Name)
		if err != nil {
			return nil, err
		}
		putLabel(l, finalKey, label.Value)
	}

	var job, instanceVal string
	if haveServiceName {
		job = serviceName.AsString()
		if job != "" {
			if ns, ok := resourceAttrs.Get(string(conventions.ServiceNamespaceKey)); ok {
				job = fmt.Sprintf("%s/%s", ns.AsString(), job)
			}
		}
	}
	if haveInstanceID {
		instanceVal = instance.AsString()
	}
	scopeLabels, err := a.scopeLabelMap(scope, schemaURL, disableScope)
	if err != nil {
		return nil, err
	}
	if err := finishLabels(l, a, job != "" && haveServiceName, job, instanceVal != "" && haveInstanceID, instanceVal, scopeLabels, external, logOnOverwrite, extras...); err != nil {
		return nil, err
	}
	return mapToLabels(l), nil
}

type preparedLabel struct {
	raw   string
	name  string
	value string
}

type byPreparedRaw []preparedLabel

func (s byPreparedRaw) Len() int           { return len(s) }
func (s byPreparedRaw) Less(i, j int) bool { return s[i].raw < s[j].raw }
func (s byPreparedRaw) Swap(i, j int)      { s[i], s[j] = s[j], s[i] }

// baseCache holds the labels that stay the same for every datapoint in one scope,
// limited to datapoint attributes whose key and value match the resource. Those are
// the attributes resource_constant_labels copies onto each point. job, instance, and
// scope labels are computed once as well. A point whose copied set differs takes the
// slow path so merge order stays the same as createAttributes.
type baseCache struct {
	ready        bool
	resource     pcommon.Resource
	scope        pcommon.InstrumentationScope
	schemaURL    string
	disableScope bool
	consts       []preparedLabel
	hasJob       bool
	job          string
	hasInstance  bool
	instance     string
	scopeLabels  map[string]string
}

func (b *baseCache) try(a *labelAsm, attrs pcommon.Map, external map[string]string, logOnOverwrite bool, extras ...string) ([]prompb.Label, bool, error) {
	if !b.ready {
		if err := b.populate(a, attrs); err != nil {
			return nil, false, err
		}
	}
	// No repeated resource labels on this scope. Building labels here would only
	// add a split over the current createAttributes path.
	if len(b.consts) == 0 {
		return nil, false, nil
	}
	vars, ok := b.variables(attrs)
	if !ok {
		return nil, false, nil
	}
	for i := range vars {
		sanitized, err := a.build(vars[i].raw)
		if err != nil {
			return nil, false, err
		}
		vars[i].name = sanitized
	}
	l := make(map[string]string, len(b.consts)+len(vars)+len(b.scopeLabels)+len(external)+len(extras)/2+2)
	mergePrepared(l, b.consts, vars)
	if err := finishLabels(l, a, b.hasJob, b.job, b.hasInstance, b.instance, b.scopeLabels, external, logOnOverwrite, extras...); err != nil {
		return nil, false, err
	}
	return mapToLabels(l), true, nil
}

func (b *baseCache) populate(a *labelAsm, attrs pcommon.Map) error {
	resourceAttrs := b.resource.Attributes()
	consts := make([]preparedLabel, 0, attrs.Len())
	for key, val := range attrs.All() {
		strVal := val.AsString()
		if strVal == "" {
			continue
		}
		rv, onResource := resourceAttrs.Get(key)
		if !onResource || rv.AsString() != strVal {
			continue
		}
		sanitized, err := a.build(key)
		if err != nil {
			return err
		}
		consts = append(consts, preparedLabel{raw: key, name: sanitized, value: strVal})
	}
	sort.Stable(byPreparedRaw(consts))
	b.consts = consts

	if serviceName, ok := resourceAttrs.Get(string(conventions.ServiceNameKey)); ok {
		job := serviceName.AsString()
		if job != "" {
			if ns, ok := resourceAttrs.Get(string(conventions.ServiceNamespaceKey)); ok {
				job = fmt.Sprintf("%s/%s", ns.AsString(), job)
			}
			b.hasJob = true
			b.job = job
		}
	}
	if instance, ok := resourceAttrs.Get(string(conventions.ServiceInstanceIDKey)); ok {
		if v := instance.AsString(); v != "" {
			b.hasInstance = true
			b.instance = v
		}
	}
	scopeLabels, err := a.scopeLabelMap(b.scope, b.schemaURL, b.disableScope)
	if err != nil {
		return err
	}
	b.scopeLabels = scopeLabels
	b.ready = true
	return nil
}

// variables returns the datapoint attributes that are not in the cached resource set.
// ok is false when this point's resource-matching attributes are not the cached set.
func (b *baseCache) variables(attrs pcommon.Map) ([]preparedLabel, bool) {
	resourceAttrs := b.resource.Attributes()
	matched := 0
	vars := make([]preparedLabel, 0, 4)
	for key, val := range attrs.All() {
		strVal := val.AsString()
		if strVal == "" {
			continue
		}
		if rv, onResource := resourceAttrs.Get(key); onResource && rv.AsString() == strVal {
			matched++
			continue
		}
		vars = append(vars, preparedLabel{raw: key, value: strVal})
	}
	if matched != len(b.consts) {
		return nil, false
	}
	for _, c := range b.consts {
		v, ok := attrs.Get(c.raw)
		if !ok || v.AsString() != c.value {
			return nil, false
		}
	}
	sort.Stable(byPreparedRaw(vars))
	return vars, true
}

func (a *labelAsm) scopeLabelMap(scope pcommon.InstrumentationScope, schemaURL string, disableScope bool) (map[string]string, error) {
	if disableScope {
		return nil, nil
	}
	out := make(map[string]string, scope.Attributes().Len()+3)
	if scope.Name() != "" {
		if key, err := a.build("otel_scope_name"); err == nil {
			out[key] = scope.Name()
		}
	}
	if scope.Version() != "" {
		if key, err := a.build("otel_scope_version"); err == nil {
			out[key] = scope.Version()
		}
	}
	if schemaURL != "" {
		if key, err := a.build("otel_scope_schema_url"); err == nil {
			out[key] = schemaURL
		}
	}
	if scope.Attributes().Len() == 0 {
		if len(out) == 0 {
			return nil, nil
		}
		return out, nil
	}
	raw := make([]prompb.Label, 0, scope.Attributes().Len())
	for k, v := range scope.Attributes().All() {
		strVal := v.AsString()
		if strVal == "" {
			continue
		}
		raw = append(raw, prompb.Label{Name: k, Value: strVal})
	}
	sort.Stable(ByLabelName(raw))
	for _, label := range raw {
		key, err := a.build("otel_scope_" + label.Name)
		if err != nil {
			continue
		}
		if key == "otel_scope_name" || key == "otel_scope_version" || key == "otel_scope_schema_url" {
			continue
		}
		putLabel(out, key, label.Value)
	}
	return out, nil
}

func finishLabels(
	l map[string]string,
	a *labelAsm,
	hasJob bool,
	job string,
	hasInstance bool,
	instance string,
	scopeLabels map[string]string,
	external map[string]string,
	logOnOverwrite bool,
	extras ...string,
) error {
	if hasJob {
		l[model.JobLabel] = job
	}
	if hasInstance {
		l[model.InstanceLabel] = instance
	}
	if len(scopeLabels) > 0 {
		maps.Copy(l, scopeLabels)
	}
	for key, val := range external {
		if _, exists := l[key]; exists {
			continue
		}
		l[key] = val
	}
	for i := 0; i+1 < len(extras); i += 2 {
		if _, found := l[extras[i]]; found && logOnOverwrite {
			log.Println("label " + extras[i] + " is overwritten. Check if Prometheus reserved labels are used.")
		}
		name := extras[i]
		if len(name) <= 4 || name[:2] != "__" || name[len(name)-2:] != "__" {
			var err error
			name, err = a.build(name)
			if err != nil {
				return err
			}
		}
		l[name] = extras[i+1]
	}
	return nil
}

func mergePrepared(dst map[string]string, consts, vars []preparedLabel) {
	i, j := 0, 0
	for i < len(consts) || j < len(vars) {
		takeConst := j == len(vars) || (i < len(consts) && consts[i].raw <= vars[j].raw)
		var p preparedLabel
		if takeConst {
			p = consts[i]
			i++
		} else {
			p = vars[j]
			j++
		}
		putLabel(dst, p.name, p.value)
	}
}

func putLabel(l map[string]string, key, val string) {
	if existing, ok := l[key]; ok {
		if existing != val {
			l[key] = existing + ";" + val
		}
		return
	}
	l[key] = val
}

func mapToLabels(l map[string]string) []prompb.Label {
	labels := make([]prompb.Label, 0, len(l))
	for k, v := range l {
		labels = append(labels, prompb.Label{Name: k, Value: v})
	}
	return labels
}

func canonicalSeries(ts map[string]*prompb.TimeSeries) []string {
	lines := make([]string, 0, len(ts))
	for _, series := range ts {
		labels := append([]prompb.Label(nil), series.Labels...)
		sort.Sort(ByLabelName(labels))
		var b strings.Builder
		for _, l := range labels {
			b.WriteString(l.Name)
			b.WriteByte('=')
			b.WriteString(l.Value)
			b.WriteByte(',')
		}
		b.WriteByte('|')
		for _, s := range series.Samples {
			b.WriteString(strconv.FormatInt(s.Timestamp, 10))
			b.WriteByte(':')
			b.WriteString(strconv.FormatFloat(s.Value, 'g', -1, 64))
			b.WriteByte(',')
		}
		lines = append(lines, b.String())
	}
	sort.Strings(lines)
	return lines
}

var repeatedResourceAttrs = [][2]string{
	{"service.name", "checkout"},
	{"service.namespace", "shop"},
	{"service.instance.id", "pod-1"},
	{"service.version", "2.1.0"},
	{"k8s.cluster.name", "prod-east"},
	{"k8s.namespace.name", "shop"},
	{"k8s.pod.name", "checkout-0"},
	{"k8s.pod.uid", "abc"},
	{"k8s.node.name", "node-a"},
	{"k8s.deployment.name", "checkout"},
	{"k8s.container.name", "app"},
	{"k8s.replicaset.name", "checkout-xyz"},
	{"cloud.provider", "azure"},
	{"cloud.region", "eastus"},
	{"cloud.availability_zone", "eastus-1"},
	{"cloud.account.id", "sub-1"},
	{"host.name", "node-a"},
	{"host.id", "host-1"},
	{"os.type", "linux"},
	{"process.pid", "4242"},
	{"telemetry.sdk.name", "opentelemetry"},
	{"telemetry.sdk.language", "go"},
	{"telemetry.sdk.version", "1.28.0"},
	{"deployment.environment", "production"},
	{"container.id", "c1"},
	{"container.image.name", "checkout:2.1.0"},
	{"elastic_target_id", "target-1"},
	{"elastic_target_type", "project"},
}

var benchMetricNames = []string{
	"system.cpu.time",
	"system.memory.usage",
	"system.disk.io",
	"system.network.io",
	"process.cpu.time",
	"k8s.pod.cpu.usage",
}

func repeatedResourceMetrics() pmetric.Metrics {
	md, sm, resource := newBenchResource(repeatedResourceAttrs)
	for m := 0; m < benchMetrics; m++ {
		addBenchGauge(sm, benchMetricNames[m], benchPoints, func(attrs pcommon.Map, i int) {
			copyPromotedResourceAttrs(attrs, resource)
			attrs.PutStr("state", benchStates[i%len(benchStates)])
			attrs.PutStr("cpu", "cpu"+strconv.Itoa(i))
		})
	}
	return md
}

func highCardMetrics() pmetric.Metrics {
	md, sm, _ := newBenchResource([][2]string{
		{"service.name", "checkout"},
		{"service.namespace", "shop"},
		{"service.instance.id", "pod-1"},
	})
	for m := 0; m < benchMetrics; m++ {
		metricName := benchMetricNames[m]
		addBenchGauge(sm, metricName, benchPoints, func(attrs pcommon.Map, i int) {
			for a := 0; a < 16; a++ {
				attrs.PutStr(fmt.Sprintf("dp.attr.%02d", a), fmt.Sprintf("%s-%d-%d", metricName, i, a))
			}
		})
	}
	return md
}

// collisionMetrics checks merge order: a point attribute that sorts before a copied
// resource attribute and sanitizes to the same name, a job overwrite, an external
// label that loses to a point attribute, and a second point whose copied set does
// not match the first point's cache.
func collisionMetrics() pmetric.Metrics {
	md, sm, resource := newBenchResource([][2]string{
		{"service.name", "api"},
		{"service.namespace", "ns"},
		{"service.instance.id", "pod"},
		{"foo_bar", "fromres"},
		{"keep.me", "yes"},
		{"extra.attr", "more"},
	})
	sm.Scope().Attributes().PutStr("foo.bar", "scope-a")
	sm.Scope().Attributes().PutStr("foo_bar", "scope-b")
	m := sm.Metrics().AppendEmpty()
	m.SetName("collision.gauge")
	g := m.SetEmptyGauge()
	for i, extra := range []bool{false, true} {
		dp := g.DataPoints().AppendEmpty()
		dp.SetDoubleValue(float64(i) + 0.5)
		dp.SetTimestamp(pcommon.Timestamp(1_700_000_000_000_000_000 + int64(i)*1_000_000))
		attrs := dp.Attributes()
		copyPromotedResourceAttrs(attrs, resource)
		if !extra {
			attrs.Remove("extra.attr")
		}
		attrs.PutStr("foo.bar", "frompoint")
		attrs.PutStr("job", "nope")
		attrs.PutStr("cluster", "frompoint")
		attrs.PutStr("state", "hot")
	}
	return md
}

var benchStates = []string{"idle", "user", "system", "iowait"}

func newBenchResource(attrs [][2]string) (pmetric.Metrics, pmetric.ScopeMetrics, pcommon.Map) {
	md := pmetric.NewMetrics()
	rm := md.ResourceMetrics().AppendEmpty()
	resource := rm.Resource().Attributes()
	for _, kv := range attrs {
		resource.PutStr(kv[0], kv[1])
	}
	sm := rm.ScopeMetrics().AppendEmpty()
	sm.SetSchemaUrl("https://opentelemetry.io/schemas/1.21.0")
	sm.Scope().SetName("github.com/open-telemetry/opentelemetry-collector-contrib/receiver/hostmetricsreceiver")
	sm.Scope().SetVersion("0.165.1")
	sm.Scope().Attributes().PutStr("otel.scope.extra", "host")
	sm.Scope().Attributes().PutStr("process.runtime", "go")
	return md, sm, resource
}

func addBenchGauge(sm pmetric.ScopeMetrics, name string, points int, attrs func(pcommon.Map, int)) {
	m := sm.Metrics().AppendEmpty()
	m.SetName(name)
	g := m.SetEmptyGauge()
	for i := 0; i < points; i++ {
		dp := g.DataPoints().AppendEmpty()
		dp.SetDoubleValue(float64(i) + 0.25)
		dp.SetTimestamp(pcommon.Timestamp(1_700_000_000_000_000_000 + int64(i)*1_000_000))
		attrs(dp.Attributes(), i)
	}
}

func copyPromotedResourceAttrs(dst pcommon.Map, src pcommon.Map) {
	for k, v := range src.All() {
		switch k {
		case string(conventions.ServiceNameKey), string(conventions.ServiceNamespaceKey), string(conventions.ServiceInstanceIDKey):
			continue
		default:
			v.CopyTo(dst.PutEmpty(k))
		}
	}
}
