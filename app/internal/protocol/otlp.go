package protocol

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Request is an OTLP metrics export, the body of every POST to MetricsPath
// and of every pull frame.
//
// It is MetricsData rather than the collector service's
// ExportMetricsServiceRequest because the two are the same message on the
// wire (one repeated resource_metrics, field 1) and the same in OTLP/JSON,
// and the service package would pull in gRPC.
type Request = metricspb.MetricsData

// ScopeName is the instrumentation scope j-mon-agent reports under. Its
// version is the agent's.
const ScopeName = "j-mon-agent"

// Resource attributes. A resource with ProcessPID is one of the host's top
// processes; any other is the host itself.
const (
	AttrHostID        = "host.id"
	AttrHostName      = "host.name"
	AttrOSType        = "os.type"
	AttrOSDescription = "os.description"
	AttrOSVersion     = "os.version"

	AttrProcessPID       = "process.pid"
	AttrProcessParentPID = "process.parent_pid"
	AttrProcessName      = "process.executable.name"
	AttrProcessCommand   = "process.command_line"
	AttrProcessUserID    = "process.user.id"
	AttrProcessOwner     = "process.owner"
	// AttrProcessState is the kernel's one-letter state. Semconv has no
	// per-process state.
	AttrProcessState = "j_mon.process.state"
)

// Metric names: the OpenTelemetry semantic conventions where they have
// one, the collector-contrib hostmetrics receiver's name where only it
// does, and j_mon.* for the rest.
const (
	MetricCPUTime      = "system.cpu.time"
	MetricCPUCount     = "system.cpu.logical.count"
	MetricLoad1        = "system.linux.cpu.load_1m"
	MetricLoad5        = "system.linux.cpu.load_5m"
	MetricLoad15       = "system.linux.cpu.load_15m"
	MetricUptime       = "system.uptime"
	MetricMemLimit     = "system.memory.limit"
	MetricMemUsage     = "system.memory.usage"
	MetricMemAvailable = "system.memory.linux.available"
	MetricPagingUsage  = "system.paging.usage"
	MetricFSUsage      = "system.filesystem.usage"
	MetricFSInodes     = "system.filesystem.inodes.usage" // hostmetrics
	MetricNetIO        = "system.network.io"
	MetricNetPackets   = "system.network.packet.count"
	MetricNetErrors    = "system.network.errors"
	MetricNetDropped   = "system.network.packet.dropped"
	// MetricRunQueue is /proc/stat's procs_running and procs_blocked
	// (hostmetrics' name), not the process-table count below.
	MetricRunQueue     = "system.processes.count"
	MetricProcessCount = "system.process.count"
	MetricThreadCount  = "j_mon.system.thread.count"

	MetricProcCPU     = "process.cpu.utilization"
	MetricProcMemory  = "process.memory.usage"
	MetricProcVirtual = "process.memory.virtual"
	MetricProcThreads = "process.thread.count"
	MetricProcDiskIO  = "j_mon.process.disk.io.rate"
)

// ParseRequest decodes an OTLP metrics request as OTLP/JSON, or as binary
// protobuf when contentType says so. Unknown JSON fields are ignored, as
// OTLP requires of a receiver.
func ParseRequest(body []byte, contentType string) (*Request, error) {
	req := &Request{}
	var err error
	if strings.HasPrefix(contentType, "application/x-protobuf") {
		err = proto.Unmarshal(body, req)
	} else {
		err = protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(body, req)
	}
	if err != nil {
		return nil, err
	}
	return req, nil
}

// Decode turns an OTLP request into one Report per host, a Sample per
// timestamp. dropped counts the resources it could not file: no host.id,
// or a process with no pid. Metrics it does not know are ignored, so a
// request from any OpenTelemetry source stores what it can.
//
// Reports and their samples come out in the order first seen. Samples are
// not validated here; callers do that, per sample or per report.
func Decode(req *Request) (reports []Report, dropped int) {
	d := decoder{hosts: map[string]int{}, samples: map[sampleKey]*building{}}
	for _, rm := range req.GetResourceMetrics() {
		attrs := attrsOf(rm.GetResource().GetAttributes())
		id := attrs.str(AttrHostID)
		if id == "" {
			dropped++
			continue
		}
		host := d.host(id)
		if _, isProcess := attrs[AttrProcessPID]; isProcess {
			if !d.process(id, attrs, rm.GetScopeMetrics()) {
				dropped++
			}
			continue
		}
		if v := attrs.str(AttrHostName); v != "" {
			host.Hostname = v
		}
		if v := attrs.str(AttrOSDescription); v != "" {
			host.OS = v
		}
		if v := attrs.str(AttrOSVersion); v != "" {
			host.Kernel = v
		}
		for _, sm := range rm.GetScopeMetrics() {
			if sm.GetScope().GetName() == ScopeName && sm.GetScope().GetVersion() != "" {
				host.AgentVersion = sm.GetScope().GetVersion()
			}
			for _, m := range sm.GetMetrics() {
				eachPoint(m, func(p *metricspb.NumberDataPoint) {
					d.hostPoint(id, m.GetName(), p)
				})
			}
		}
	}
	return d.finish(), dropped
}

type sampleKey struct {
	host string
	at   uint64
}

// building is a sample being assembled from points that may arrive in any
// order, across several resources.
type building struct {
	sample *Sample
	fs     map[string]int
	net    map[string]int
	procs  []*buildingProcess
}

type buildingProcess struct {
	p           Process
	utilization float64
	window      float64
}

type decoder struct {
	reports []Report
	hosts   map[string]int
	order   []sampleKey
	samples map[sampleKey]*building
}

func (d *decoder) host(id string) *Host {
	i, ok := d.hosts[id]
	if !ok {
		i = len(d.reports)
		d.hosts[id] = i
		d.reports = append(d.reports, Report{Host: Host{ID: id}})
	}
	return &d.reports[i].Host
}

func (d *decoder) sample(host string, at uint64) *building {
	k := sampleKey{host, at}
	b, ok := d.samples[k]
	if !ok {
		b = &building{
			sample: &Sample{At: time.Unix(0, int64(at)).UTC()},
			fs:     map[string]int{},
			net:    map[string]int{},
		}
		d.samples[k] = b
		d.order = append(d.order, k)
	}
	return b
}

func (d *decoder) hostPoint(host, name string, p *metricspb.NumberDataPoint) {
	b := d.sample(host, p.GetTimeUnixNano())
	s := b.sample
	attrs := attrsOf(p.GetAttributes())
	switch name {
	case MetricCPUTime:
		v := number(p)
		t := &s.CPU.Time
		switch attrs.str("cpu.mode") {
		case "user":
			t.User = v
		case "nice":
			t.Nice = v
		case "system":
			t.System = v
		case "idle":
			t.Idle = v
		case "iowait":
			t.Iowait = v
		case "interrupt":
			t.IRQ = v
		case "softirq":
			t.SoftIRQ = v
		case "steal":
			t.Steal = v
		}
	case MetricCPUCount:
		d.host(host).Cores = int(count(p))
	case MetricLoad1:
		s.CPU.Load1 = number(p)
	case MetricLoad5:
		s.CPU.Load5 = number(p)
	case MetricLoad15:
		s.CPU.Load15 = number(p)
	case MetricUptime:
		s.UptimeSecs = uint64(math.Max(number(p), 0))
	case MetricMemLimit:
		s.Memory.TotalBytes = count(p)
	case MetricMemUsage:
		switch attrs.str("system.memory.state") {
		case "used":
			s.Memory.UsedBytes = count(p)
		case "available":
			s.Memory.AvailableBytes = count(p)
		}
	case MetricMemAvailable:
		s.Memory.AvailableBytes = count(p)
	case MetricPagingUsage:
		switch attrs.str("system.paging.state") {
		case "used":
			s.Memory.SwapUsedBytes = count(p)
			s.Memory.SwapTotalBytes += count(p)
		case "free":
			s.Memory.SwapTotalBytes += count(p)
		}
	case MetricFSUsage, MetricFSInodes:
		mount := attrs.str("system.filesystem.mountpoint")
		if mount == "" {
			return
		}
		f := b.filesystem(mount, attrs)
		state, v := attrs.str("system.filesystem.state"), count(p)
		if name == MetricFSInodes {
			switch state {
			case "used":
				f.InodesUsed = v
				f.InodesTotal += v
			case "free":
				f.InodesTotal += v
			}
			return
		}
		switch state {
		case "used":
			f.UsedBytes = v
		case "free":
			f.AvailableBytes = v
		case "reserved":
			// Only root may use these, so they count towards the total
			// but not towards fullness.
		default:
			return
		}
		f.TotalBytes += v
	case MetricNetIO, MetricNetPackets, MetricNetErrors, MetricNetDropped:
		// Semconv names the interface system.device.name on packet.count
		// and network.interface.name on the others.
		iface := attrs.str("network.interface.name")
		if iface == "" {
			iface = attrs.str("system.device.name")
		}
		if iface == "" {
			return
		}
		n := b.iface(iface)
		rx := attrs.str("network.io.direction") == "receive"
		v := count(p)
		var field *[2]*uint64
		switch name {
		case MetricNetIO:
			field = &[2]*uint64{&n.RxBytes, &n.TxBytes}
		case MetricNetPackets:
			field = &[2]*uint64{&n.RxPackets, &n.TxPackets}
		case MetricNetErrors:
			field = &[2]*uint64{&n.RxErrors, &n.TxErrors}
		case MetricNetDropped:
			field = &[2]*uint64{&n.RxDropped, &n.TxDropped}
		}
		if rx {
			*field[0] = v
		} else {
			*field[1] = v
		}
	case MetricRunQueue:
		switch attrs.str("status") {
		case "running":
			s.ProcsRunning = int(count(p))
		case "blocked":
			s.ProcsBlocked = int(count(p))
		}
	case MetricProcessCount:
		procs := s.processes()
		v := int(count(p))
		procs.Total += v
		switch attrs.str("process.state") {
		case "running":
			procs.Running = v
		case "sleeping":
			procs.Sleeping = v
		case "blocked":
			procs.Blocked = v
		case "defunct":
			procs.Zombie = v
		case "stopped":
			procs.Stopped = v
		}
	case MetricThreadCount:
		s.processes().Threads = int(count(p))
	}
}

// process files one process resource into the samples its points belong
// to. It reports false if the resource carries no usable pid.
func (d *decoder) process(host string, attrs attrs, scopes []*metricspb.ScopeMetrics) bool {
	pid, ok := attrs.int(AttrProcessPID)
	if !ok {
		return false
	}
	base := Process{
		PID:     int(pid),
		Name:    attrs.str(AttrProcessName),
		Command: attrs.str(AttrProcessCommand),
		State:   attrs.str(AttrProcessState),
	}
	if v, ok := attrs.int(AttrProcessParentPID); ok {
		base.PPID = int(v)
	}
	if v, ok := attrs.int(AttrProcessUserID); ok {
		base.UID = int(v)
	}
	if _, ok := attrs[AttrProcessOwner]; ok {
		owner := attrs.str(AttrProcessOwner)
		base.User = &owner
	}

	// One resource is one process, but it may carry points at several
	// timestamps; each is that process in a different sample.
	byTime := map[uint64]*buildingProcess{}
	at := func(t uint64) *buildingProcess {
		bp, ok := byTime[t]
		if !ok {
			bp = &buildingProcess{p: base}
			if base.User != nil {
				user := *base.User
				bp.p.User = &user
			}
			byTime[t] = bp
			b := d.sample(host, t)
			b.procs = append(b.procs, bp)
			b.sample.processes()
		}
		return bp
	}
	for _, sm := range scopes {
		for _, m := range sm.GetMetrics() {
			eachPoint(m, func(p *metricspb.NumberDataPoint) {
				bp := at(p.GetTimeUnixNano())
				switch m.GetName() {
				case MetricProcCPU:
					bp.utilization = number(p)
					if start := p.GetStartTimeUnixNano(); start > 0 && start < p.GetTimeUnixNano() {
						bp.window = float64(p.GetTimeUnixNano()-start) / 1e9
					}
				case MetricProcMemory:
					bp.p.RSSBytes = count(p)
				case MetricProcVirtual:
					bp.p.VirtualBytes = count(p)
				case MetricProcThreads:
					bp.p.Threads = int(count(p))
				case MetricProcDiskIO:
					if bp.p.IO == nil {
						bp.p.IO = &ProcessIO{}
					}
					switch attrsOf(p.GetAttributes()).str("disk.io.direction") {
					case "read":
						bp.p.IO.ReadBytesPerSec = number(p)
					case "write":
						bp.p.IO.WriteBytesPerSec = number(p)
					}
				}
			})
		}
	}
	return true
}

func (d *decoder) finish() []Report {
	for _, k := range d.order {
		b := d.samples[k]
		s := b.sample
		r := &d.reports[d.hosts[k.host]]
		if s.Memory.TotalBytes == 0 {
			s.Memory.TotalBytes = s.Memory.UsedBytes + s.Memory.AvailableBytes
		}
		cores := float64(max(r.Host.Cores, 1))
		for _, bp := range b.procs {
			p := bp.p
			// Back from semconv's share of every core to a share of one,
			// the way top and the display count it.
			p.CPUPct = bp.utilization * 100 * cores
			if s.Memory.TotalBytes > 0 {
				p.MemPct = float64(p.RSSBytes) / float64(s.Memory.TotalBytes) * 100
			}
			if bp.window > 0 {
				s.ElapsedSecs = bp.window
			}
			s.Processes.Top = append(s.Processes.Top, p)
		}
		r.Samples = append(r.Samples, *s)
	}
	return d.reports
}

func (b *building) filesystem(mount string, attrs attrs) *Filesystem {
	s := b.sample
	i, ok := b.fs[mount]
	if !ok {
		i = len(s.Filesystems)
		b.fs[mount] = i
		s.Filesystems = append(s.Filesystems, Filesystem{
			MountPoint: mount,
			Device:     attrs.str("system.device.name"),
			FSType:     attrs.str("system.filesystem.type"),
		})
	}
	return &s.Filesystems[i]
}

func (b *building) iface(name string) *Net {
	s := b.sample
	i, ok := b.net[name]
	if !ok {
		i = len(s.Net)
		b.net[name] = i
		s.Net = append(s.Net, Net{Iface: name})
	}
	return &s.Net[i]
}

func (s *Sample) processes() *Processes {
	if s.Processes == nil {
		s.Processes = &Processes{}
	}
	return s.Processes
}

// eachPoint visits the number data points of a gauge or sum. Other kinds
// (histograms, summaries) carry nothing the collector stores.
func eachPoint(m *metricspb.Metric, fn func(*metricspb.NumberDataPoint)) {
	var points []*metricspb.NumberDataPoint
	switch data := m.GetData().(type) {
	case *metricspb.Metric_Gauge:
		points = data.Gauge.GetDataPoints()
	case *metricspb.Metric_Sum:
		points = data.Sum.GetDataPoints()
	}
	for _, p := range points {
		if p.GetTimeUnixNano() == 0 {
			continue
		}
		fn(p)
	}
}

func number(p *metricspb.NumberDataPoint) float64 {
	switch v := p.GetValue().(type) {
	case *metricspb.NumberDataPoint_AsDouble:
		return v.AsDouble
	case *metricspb.NumberDataPoint_AsInt:
		return float64(v.AsInt)
	}
	return 0
}

// count is a point as a non-negative integer.
func count(p *metricspb.NumberDataPoint) uint64 {
	switch v := p.GetValue().(type) {
	case *metricspb.NumberDataPoint_AsInt:
		return uint64(max(v.AsInt, 0))
	case *metricspb.NumberDataPoint_AsDouble:
		if v.AsDouble > 0 && !math.IsInf(v.AsDouble, 1) {
			return uint64(math.Round(v.AsDouble))
		}
	}
	return 0
}

type attrs map[string]*commonpb.AnyValue

func attrsOf(kvs []*commonpb.KeyValue) attrs {
	a := make(attrs, len(kvs))
	for _, kv := range kvs {
		a[kv.GetKey()] = kv.GetValue()
	}
	return a
}

func (a attrs) str(key string) string { return a[key].GetStringValue() }

func (a attrs) int(key string) (int64, bool) {
	v, ok := a[key]
	if !ok {
		return 0, false
	}
	if iv, ok := v.GetValue().(*commonpb.AnyValue_IntValue); ok {
		return iv.IntValue, true
	}
	return 0, false
}

// Encode is Decode's inverse for one report: what j-mon-agent sends, built
// from the collector's own types. It is how tests and the e2e harness speak
// the protocol, and how a collector would forward what it stored.
func Encode(r *Report) *Request {
	hostAttrs := []*commonpb.KeyValue{strAttr(AttrHostID, r.Host.ID), strAttr(AttrOSType, "linux")}
	if r.Host.Hostname != "" {
		hostAttrs = append(hostAttrs, strAttr(AttrHostName, r.Host.Hostname))
	}
	if r.Host.OS != "" {
		hostAttrs = append(hostAttrs, strAttr(AttrOSDescription, r.Host.OS))
	}
	if r.Host.Kernel != "" {
		hostAttrs = append(hostAttrs, strAttr(AttrOSVersion, r.Host.Kernel))
	}
	scope := &commonpb.InstrumentationScope{Name: ScopeName, Version: r.Host.AgentVersion}
	cores := float64(max(r.Host.Cores, 1))

	req := &Request{}
	for i := range r.Samples {
		s := &r.Samples[i]
		e := encoder{at: uint64(s.At.UnixNano())}
		if s.UptimeSecs > 0 && e.at > s.UptimeSecs*1e9 {
			e.boot = e.at - s.UptimeSecs*1e9
		}
		t := s.CPU.Time
		e.sum(MetricCPUTime, "s", true,
			e.dbl(t.User, "cpu.mode", "user"), e.dbl(t.Nice, "cpu.mode", "nice"),
			e.dbl(t.System, "cpu.mode", "system"), e.dbl(t.Idle, "cpu.mode", "idle"),
			e.dbl(t.Iowait, "cpu.mode", "iowait"), e.dbl(t.IRQ, "cpu.mode", "interrupt"),
			e.dbl(t.SoftIRQ, "cpu.mode", "softirq"), e.dbl(t.Steal, "cpu.mode", "steal"))
		if r.Host.Cores > 0 {
			e.sum(MetricCPUCount, "{cpu}", false, e.int(uint64(r.Host.Cores)))
		}
		e.gauge(MetricLoad1, "{thread}", e.dbl(s.CPU.Load1))
		e.gauge(MetricLoad5, "{thread}", e.dbl(s.CPU.Load5))
		e.gauge(MetricLoad15, "{thread}", e.dbl(s.CPU.Load15))
		e.gauge(MetricUptime, "s", e.dbl(float64(s.UptimeSecs)))
		m := s.Memory
		e.sum(MetricMemLimit, "By", false, e.int(m.TotalBytes))
		e.sum(MetricMemUsage, "By", false,
			e.int(m.UsedBytes, "system.memory.state", "used"),
			e.int(m.AvailableBytes, "system.memory.state", "available"))
		e.sum(MetricPagingUsage, "By", false,
			e.int(m.SwapUsedBytes, "system.paging.state", "used"),
			e.int(m.SwapTotalBytes-min(m.SwapUsedBytes, m.SwapTotalBytes), "system.paging.state", "free"))
		var fsUsage, fsInodes []*metricspb.NumberDataPoint
		for _, f := range s.Filesystems {
			fa := []string{"system.device.name", f.Device, "system.filesystem.mountpoint", f.MountPoint, "system.filesystem.type", f.FSType}
			reserved := f.TotalBytes - min(f.UsedBytes+f.AvailableBytes, f.TotalBytes)
			fsUsage = append(fsUsage,
				e.int(f.UsedBytes, append(fa, "system.filesystem.state", "used")...),
				e.int(f.AvailableBytes, append(fa, "system.filesystem.state", "free")...),
				e.int(reserved, append(fa, "system.filesystem.state", "reserved")...))
			fsInodes = append(fsInodes,
				e.int(f.InodesUsed, append(fa, "system.filesystem.state", "used")...),
				e.int(f.InodesTotal-min(f.InodesUsed, f.InodesTotal), append(fa, "system.filesystem.state", "free")...))
		}
		if len(s.Filesystems) > 0 {
			e.sum(MetricFSUsage, "By", false, fsUsage...)
			e.sum(MetricFSInodes, "{inode}", false, fsInodes...)
		}
		if len(s.Net) > 0 {
			for _, nm := range []struct {
				name, unit, key string
				rx, tx          func(Net) uint64
			}{
				{MetricNetIO, "By", "network.interface.name", func(n Net) uint64 { return n.RxBytes }, func(n Net) uint64 { return n.TxBytes }},
				{MetricNetPackets, "{packet}", "system.device.name", func(n Net) uint64 { return n.RxPackets }, func(n Net) uint64 { return n.TxPackets }},
				{MetricNetErrors, "{error}", "network.interface.name", func(n Net) uint64 { return n.RxErrors }, func(n Net) uint64 { return n.TxErrors }},
				{MetricNetDropped, "{packet}", "network.interface.name", func(n Net) uint64 { return n.RxDropped }, func(n Net) uint64 { return n.TxDropped }},
			} {
				var points []*metricspb.NumberDataPoint
				for _, n := range s.Net {
					points = append(points,
						e.int(nm.rx(n), nm.key, n.Iface, "network.io.direction", "receive"),
						e.int(nm.tx(n), nm.key, n.Iface, "network.io.direction", "transmit"))
				}
				e.sum(nm.name, nm.unit, true, points...)
			}
		}
		e.sum(MetricRunQueue, "{process}", false,
			e.int(uint64(s.ProcsRunning), "status", "running"),
			e.int(uint64(s.ProcsBlocked), "status", "blocked"))

		var procResources []*metricspb.ResourceMetrics
		if p := s.Processes; p != nil {
			counted := p.Running + p.Sleeping + p.Blocked + p.Zombie + p.Stopped
			e.sum(MetricProcessCount, "{process}", false,
				e.int(uint64(p.Running), "process.state", "running"),
				e.int(uint64(p.Sleeping), "process.state", "sleeping"),
				e.int(uint64(p.Blocked), "process.state", "blocked"),
				e.int(uint64(p.Zombie), "process.state", "defunct"),
				e.int(uint64(p.Stopped), "process.state", "stopped"),
				e.int(uint64(max(p.Total-counted, 0)), "process.state", "other"))
			e.sum(MetricThreadCount, "{thread}", false, e.int(uint64(p.Threads)))
			for _, proc := range p.Top {
				procResources = append(procResources, encodeProcess(hostAttrs, scope, s, proc, cores))
			}
		}
		req.ResourceMetrics = append(req.ResourceMetrics, &metricspb.ResourceMetrics{
			Resource:     &resourcepb.Resource{Attributes: hostAttrs},
			ScopeMetrics: []*metricspb.ScopeMetrics{{Scope: scope, Metrics: e.metrics}},
		})
		req.ResourceMetrics = append(req.ResourceMetrics, procResources...)
	}
	return req
}

func encodeProcess(hostAttrs []*commonpb.KeyValue, scope *commonpb.InstrumentationScope, s *Sample, p Process, cores float64) *metricspb.ResourceMetrics {
	attrs := append([]*commonpb.KeyValue{}, hostAttrs...)
	attrs = append(attrs,
		intAttr(AttrProcessPID, int64(p.PID)),
		intAttr(AttrProcessParentPID, int64(p.PPID)),
		strAttr(AttrProcessName, p.Name),
		strAttr(AttrProcessCommand, p.Command),
		strAttr(AttrProcessState, p.State),
		intAttr(AttrProcessUserID, int64(p.UID)))
	if p.User != nil {
		attrs = append(attrs, strAttr(AttrProcessOwner, *p.User))
	}
	e := encoder{at: uint64(s.At.UnixNano())}
	window := e.at - min(uint64(s.ElapsedSecs*1e9), e.at)
	e.gaugeSince(MetricProcCPU, "1", window, e.dbl(p.CPUPct/100/cores))
	e.sum(MetricProcMemory, "By", false, e.int(p.RSSBytes))
	e.sum(MetricProcVirtual, "By", false, e.int(p.VirtualBytes))
	e.sum(MetricProcThreads, "{thread}", false, e.int(uint64(p.Threads)))
	if p.IO != nil {
		e.gaugeSince(MetricProcDiskIO, "By/s", window,
			e.dbl(p.IO.ReadBytesPerSec, "disk.io.direction", "read"),
			e.dbl(p.IO.WriteBytesPerSec, "disk.io.direction", "write"))
	}
	return &metricspb.ResourceMetrics{
		Resource:     &resourcepb.Resource{Attributes: attrs},
		ScopeMetrics: []*metricspb.ScopeMetrics{{Scope: scope, Metrics: e.metrics}},
	}
}

type encoder struct {
	at, boot uint64
	metrics  []*metricspb.Metric
}

func (e *encoder) point(kv []string) *metricspb.NumberDataPoint {
	p := &metricspb.NumberDataPoint{TimeUnixNano: e.at}
	for i := 0; i+1 < len(kv); i += 2 {
		p.Attributes = append(p.Attributes, strAttr(kv[i], kv[i+1]))
	}
	return p
}

func (e *encoder) int(v uint64, kv ...string) *metricspb.NumberDataPoint {
	p := e.point(kv)
	p.Value = &metricspb.NumberDataPoint_AsInt{AsInt: int64(min(v, math.MaxInt64))}
	return p
}

func (e *encoder) dbl(v float64, kv ...string) *metricspb.NumberDataPoint {
	p := e.point(kv)
	p.Value = &metricspb.NumberDataPoint_AsDouble{AsDouble: v}
	return p
}

func (e *encoder) sum(name, unit string, monotonic bool, points ...*metricspb.NumberDataPoint) {
	for _, p := range points {
		p.StartTimeUnixNano = e.boot
	}
	e.metrics = append(e.metrics, &metricspb.Metric{Name: name, Unit: unit, Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{
		AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
		IsMonotonic:            monotonic,
		DataPoints:             points,
	}}})
}

func (e *encoder) gauge(name, unit string, points ...*metricspb.NumberDataPoint) {
	e.metrics = append(e.metrics, &metricspb.Metric{Name: name, Unit: unit, Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: points}}})
}

func (e *encoder) gaugeSince(name, unit string, start uint64, points ...*metricspb.NumberDataPoint) {
	for _, p := range points {
		p.StartTimeUnixNano = start
	}
	e.gauge(name, unit, points...)
}

func strAttr(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

func intAttr(k string, v int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v}}}
}

// MarshalJSON renders a request as OTLP/JSON.
func MarshalJSON(req *Request) ([]byte, error) {
	return protojson.Marshal(req)
}

var errNoHosts = errors.New("no resource carries host.id")

// DecodeRequest is Decode for an ingest path that needs at least one host:
// a request with none is an error rather than an empty success.
func DecodeRequest(req *Request) ([]Report, int, error) {
	reports, dropped := Decode(req)
	if len(reports) == 0 {
		if dropped > 0 {
			return nil, dropped, fmt.Errorf("%w (%d resources)", errNoHosts, dropped)
		}
		return nil, 0, errors.New("request carries no metrics")
	}
	return reports, dropped, nil
}
