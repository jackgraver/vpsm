package protocol

import (
	"math"
	"os"
	"reflect"
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"
)

// decodeGolden decodes the file mini-bot's own tests write
// (mini-bot/src/wire.rs), so this end is checked against the agent's real
// output rather than against a copy of it.
func decodeGolden(t *testing.T) Report {
	t.Helper()
	raw, err := os.ReadFile("testdata/mini-bot-sample.json")
	if err != nil {
		t.Fatal(err)
	}
	req, err := ParseRequest(raw, "application/json")
	if err != nil {
		t.Fatalf("ParseRequest: %v", err)
	}
	reports, dropped := Decode(req)
	if dropped != 0 || len(reports) != 1 {
		t.Fatalf("Decode = %d reports, %d dropped; want 1, 0", len(reports), dropped)
	}
	if err := reports[0].Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	return reports[0]
}

func TestDecodesMiniBotOutput(t *testing.T) {
	r := decodeGolden(t)
	const gib = 1 << 30

	wantHost := Host{ID: "web-01", Hostname: "web-01", OS: "Debian GNU/Linux 13", Kernel: "6.18.53", Cores: 2, AgentVersion: "0.0.0-test"}
	if r.Host != wantHost {
		t.Errorf("Host = %+v\nwant %+v", r.Host, wantHost)
	}
	if len(r.Samples) != 1 {
		t.Fatalf("samples = %d, want 1", len(r.Samples))
	}
	s := r.Samples[0]
	if want := time.UnixMilli(1_794_779_883_456).UTC(); !s.At.Equal(want) {
		t.Errorf("At = %s, want %s", s.At, want)
	}
	if s.UptimeSecs != 90_061 || s.ElapsedSecs != 5 || s.ProcsRunning != 3 || s.ProcsBlocked != 1 {
		t.Errorf("uptime/elapsed/procs = %d %g %d %d", s.UptimeSecs, s.ElapsedSecs, s.ProcsRunning, s.ProcsBlocked)
	}
	// 100 Hz ticks, as seconds.
	wantCPU := CPUTime{User: 40, Nice: 0.1, System: 9, Idle: 300, Iowait: 2, IRQ: 0.5, SoftIRQ: 0.8, Steal: 0.15}
	if s.CPU.Time != wantCPU {
		t.Errorf("CPU = %+v\nwant %+v", s.CPU.Time, wantCPU)
	}
	if s.CPU.Load1 != 0.5 || s.CPU.Load5 != 1 || s.CPU.Load15 != 0.75 {
		t.Errorf("load = %g %g %g", s.CPU.Load1, s.CPU.Load5, s.CPU.Load15)
	}
	wantMem := Memory{TotalBytes: 16 * gib, UsedBytes: 4 * gib, AvailableBytes: 12 * gib, SwapTotalBytes: 2 * gib, SwapUsedBytes: 512 << 20}
	if s.Memory != wantMem {
		t.Errorf("Memory = %+v\nwant %+v", s.Memory, wantMem)
	}
	wantFS := []Filesystem{{Device: "/dev/vda1", MountPoint: "/", FSType: "ext4", TotalBytes: 40 * gib, UsedBytes: 12 * gib, AvailableBytes: 28 * gib, InodesTotal: 1000, InodesUsed: 40}}
	if !reflect.DeepEqual(s.Filesystems, wantFS) {
		t.Errorf("Filesystems = %+v\nwant %+v", s.Filesystems, wantFS)
	}
	wantNet := []Net{{Iface: "eth0", RxBytes: 9_000_000, TxBytes: 4_000_000, RxPackets: 42_000, TxPackets: 31_000, RxDropped: 2}}
	if !reflect.DeepEqual(s.Net, wantNet) {
		t.Errorf("Net = %+v\nwant %+v", s.Net, wantNet)
	}

	p := s.Processes
	if p == nil {
		t.Fatal("no process snapshot")
	}
	if p.Total != 284 || p.Threads != 1104 || p.Running != 3 || p.Sleeping != 280 || p.Blocked != 1 {
		t.Errorf("summary = %+v", *p)
	}
	if len(p.Top) != 2 {
		t.Fatalf("top = %d entries, want 2", len(p.Top))
	}
	nginx, kworker := p.Top[0], p.Top[1]
	if nginx.PID != 1234 || nginx.PPID != 1 || nginx.Name != "nginx" || nginx.Command != "nginx: worker process" ||
		nginx.State != "S" || nginx.UID != 33 || nginx.User == nil || *nginx.User != "www-data" || nginx.Threads != 1 ||
		nginx.RSSBytes != 520<<20 || nginx.VirtualBytes != 1<<30 {
		t.Errorf("nginx = %+v", nginx)
	}
	// A share of one core again, from semconv's share of both.
	if math.Abs(nginx.CPUPct-42.5) > 1e-9 {
		t.Errorf("nginx CPUPct = %g, want 42.5", nginx.CPUPct)
	}
	if math.Abs(nginx.MemPct-520.0/16/1024*100) > 1e-9 {
		t.Errorf("nginx MemPct = %g", nginx.MemPct)
	}
	if nginx.IO == nil || nginx.IO.ReadBytesPerSec != 1<<20 || nginx.IO.WriteBytesPerSec != 0 {
		t.Errorf("nginx IO = %+v", nginx.IO)
	}
	if kworker.Name != "kworker/0:1" || kworker.IO != nil {
		t.Errorf("kworker = %+v; io was not measured and must stay nil", kworker)
	}
}

func TestEncodeRoundTrips(t *testing.T) {
	r := decodeGolden(t)
	// A second, spooled sample with no process list.
	later := r.Samples[0]
	later.At = later.At.Add(5 * time.Second)
	later.Processes = nil
	later.ElapsedSecs = 0
	r.Samples = append(r.Samples, later)

	for _, contentType := range []string{"application/json", "application/x-protobuf"} {
		var raw []byte
		var err error
		if contentType == "application/json" {
			raw, err = MarshalJSON(Encode(&r))
		} else {
			raw, err = proto.Marshal(Encode(&r))
		}
		if err != nil {
			t.Fatal(err)
		}
		req, err := ParseRequest(raw, contentType)
		if err != nil {
			t.Fatalf("%s: ParseRequest: %v", contentType, err)
		}
		got, dropped := Decode(req)
		if dropped != 0 || len(got) != 1 {
			t.Fatalf("%s: Decode = %d reports, %d dropped", contentType, len(got), dropped)
		}
		// CPU share goes through a division and back.
		for _, s := range got[0].Samples {
			if s.Processes != nil {
				for i := range s.Processes.Top {
					s.Processes.Top[i].CPUPct = math.Round(s.Processes.Top[i].CPUPct*1e6) / 1e6
				}
			}
		}
		if !reflect.DeepEqual(got[0], r) {
			t.Errorf("%s: round trip changed the report:\n got %+v\nwant %+v", contentType, got[0], r)
		}
	}
}

// TestNullsSurviveTheWire protects the distinction the agent was explicit
// about: an unresolved user or unmeasured io means "could not measure", and
// must not round-trip into a zero or an empty name.
func TestNullsSurviveTheWire(t *testing.T) {
	r := decodeGolden(t)
	r.Samples[0].Processes.Top[0].User = nil
	got, _ := Decode(Encode(&r))
	top := got[0].Samples[0].Processes.Top
	if top[0].User != nil {
		t.Errorf("absent user decoded to %q, want nil", *top[0].User)
	}
	if top[1].IO != nil {
		t.Errorf("absent io decoded to %+v, want nil", top[1].IO)
	}
	empty := ""
	r.Samples[0].Processes.Top[0].User = &empty
	got, _ = Decode(Encode(&r))
	if u := got[0].Samples[0].Processes.Top[0].User; u == nil || *u != "" {
		t.Errorf("empty user decoded to %v, want a pointer to empty", u)
	}
}

// TestForeignMetricsAreIgnored keeps the collector a tolerant OTLP
// receiver: metrics and attributes it does not know, from a newer agent or
// any other OpenTelemetry source, are skipped rather than failing the
// request, and a resource it cannot file is counted, not fatal.
func TestForeignMetricsAreIgnored(t *testing.T) {
	r := decodeGolden(t)
	req := Encode(&r)
	host := req.ResourceMetrics[0]
	host.ScopeMetrics[0].Metrics = append(host.ScopeMetrics[0].Metrics, &metricspb.Metric{
		Name: "system.gpu.utilization",
		Data: &metricspb.Metric_Histogram{Histogram: &metricspb.Histogram{}},
	})
	req.ResourceMetrics = append(req.ResourceMetrics, &metricspb.ResourceMetrics{
		Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{strAttr("service.name", "checkout")}},
	})
	got, dropped := Decode(req)
	if dropped != 1 {
		t.Errorf("dropped = %d, want 1 (the resource with no host.id)", dropped)
	}
	if len(got) != 1 || len(got[0].Samples) != 1 {
		t.Fatalf("Decode = %+v", got)
	}
}

func TestDecodeRequestNeedsAHost(t *testing.T) {
	if _, _, err := DecodeRequest(&Request{}); err == nil {
		t.Error("an empty request decoded without error")
	}
}

func TestMetricsPathIsOTLPs(t *testing.T) {
	if MetricsPath != "/v1/metrics" {
		t.Errorf("MetricsPath = %q, want OTLP/HTTP's /v1/metrics", MetricsPath)
	}
}
