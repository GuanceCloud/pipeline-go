package arbiter

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp"
	funcs "github.com/GuanceCloud/pipeline-go/pkg/arbiter/builtin-funcs"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/dql"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/trigger"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

const loopRule = `
hits=0
for i=0;i<128;i+=1 {
 action=lowercase("DENY")
 if action=="deny" && cidr("10.1.2.3","10.0.0.0/8"){
 hits+=1
 }
}
printf("%v",hits)
`

const legacyWaveEquivalent = `
events=["skip","deny","block"]
risk=0
for i=0;i<len(events);i+=1 {
 if !(events[i] in ["allow","skip"]){risk+=i}
}
for ;risk<2; {risk+=1}
if risk>=2 {trigger(risk,"high")}
printf("%d",risk)
`

func BenchmarkArbiterEngines(b *testing.B) {
	for _, rule := range []struct{ name, legacy, register string }{
		{"Detection", detectionRule, detectionRule},
		{"Loop", loopRule, loopRule},
		{"Wave1", legacyWaveEquivalent, waveRule},
	} {
		for _, engine := range []string{"Legacy", "VM"} {
			for _, mode := range []string{"Precompiled", "Cached"} {
				b.Run(rule.name+"/"+engine+"/"+mode, func(b *testing.B) {
					src := rule.legacy
					options := []Opt{WithEngineLegacy()}
					if engine == "VM" {
						src = rule.register
						options = []Opt{WithEngineVM()}
						if rule.name == "Wave1" {
							options = append(options, WithWave1())
						}
					}
					cache := NewProgramCache(4)
					options = append(options, WithProgramCache(cache), WithStdout(io.Discard), WithDQLClient(fixture{}), WithLogWriter(&logWriter{}), func(c *Config) { WithTrigger(trigger.NewTr())(c) })
					compiled, err := Compile("rule", src, options...)
					if err != nil {
						b.Fatal(err)
					}
					b.ReportAllocs()
					for b.Loop() {
						if mode == "Cached" {
							err = Run("rule", src, options...)
						} else {
							err = compiled.Run(options...)
						}
						if err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		}
	}
}

// Use identical HTTP response bytes for the two decoders. Transport and
// server scheduling are excluded, request construction and body reads included.
type dqlResponse []byte

func (body dqlResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Body.Close()
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body))}, nil
}
func serveDQL(t testing.TB, body []byte) {
	old := arbiterhttp.DQL.Transport
	arbiterhttp.DQL.Transport = dqlResponse(body)
	t.Cleanup(func() { arbiterhttp.DQL.Transport = old })
}
func numericRows(n int) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"content":[{"Series":[{"name":"cpu","tags":{"host":"host-a"},"columns":["time","value"],"values":[`)
	for i := 0; i < n; i++ {
		if i != 0 {
			buf.WriteByte(',')
		}
		fmt.Fprintf(&buf, "[%d,%d.5]", 1700000000000+i, i)
	}
	buf.WriteString(`]}]}]}`)
	return buf.Bytes()
}

type rowsOnly struct{ dql.DQL }

const seriesRule = `
r=dql("M::cpu",limit=100000)
values=dql_series_get(r,"value")
host=dql_series_first(r,"host")
n=len(values[0])
`

func BenchmarkArbiterDQL(b *testing.B) {
	for _, n := range []int{10000, 100000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			serveDQL(b, numericRows(n))
			cli := dql.NewDQLKodo("http://fixture.invalid", "ws", nil)
			for _, tc := range []struct {
				name   string
				engine Opt
				client dql.DQL
			}{
				{"LegacyRows", WithEngineLegacy(), rowsOnly{cli}},
				{"LegacyView", WithEngineLegacy(), cli},
				{"VMView", WithEngineVM(), cli},
			} {
				b.Run(tc.name, func(b *testing.B) {
					s, err := Compile("series", seriesRule, tc.engine)
					if err != nil {
						b.Fatal(err)
					}
					client := WithDQLClient(tc.client)
					b.ReportAllocs()
					for b.Loop() {
						if err := s.Run(client); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}

func BenchmarkArbiterSSACIDRScoringLoop(b *testing.B) {
	runVMProg := func(b *testing.B, prog *vm.Program) {
		v := vm.Acquire()
		defer vm.Release(v)
		opts := vm.ExecOptions{
			PrivateV2: map[runtimev2.TaskP]any{funcs.PStdout: io.Discard},
		}
		b.ReportAllocs()
		for b.Loop() {
			if err := v.Execute(prog, opts); err != nil {
				b.Fatal(err)
			}
		}
	}

	b.Run("Legacy", func(b *testing.B) {
		compiled, err := Compile("cidr_leg.p", cidrScoringLegacyEquivRule, WithEngineLegacy())
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for b.Loop() {
			if err := compiled.Run(WithStdout(io.Discard)); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("VM_Wave1_BarrierOn", func(b *testing.B) {
		// Clone default Arbiter registry with NoLocalMutation forced false for before/after comparison.
		orig := funcs.BuildArbiterVMRegistry(funcs.Funcs)
		rb := vm.NewRegistryBuilder()
		for name := range funcs.Funcs {
			if sp, ok := orig.Lookup(name); ok {
				sp.NoLocalMutation = false
				rb.MustRegister(sp)
			}
		}
		prog, err := vm.CompileSource("cidr_on.p", cidrScoringWaveRule, vm.CompileOptions{
			Profile:     vm.ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
			Registry:    rb.Build(),
		})
		if err != nil {
			b.Fatal(err)
		}
		runVMProg(b, prog)
	})

	b.Run("VM_Wave1_BarrierOff", func(b *testing.B) {
		compiled, err := Compile("cidr_off.p", cidrScoringWaveRule, WithEngineVM(), WithWave1())
		if err != nil {
			b.Fatal(err)
		}
		runVMProg(b, compiled.script.Program)
	})
}
