package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/config"
	"gitee.com/legeosoft_legendzhu/OpsGuard/Worker/internal/docker"

	"gopkg.in/yaml.v3"
)

// Drift governance (P0-4): emergency fixes applied directly on the engine
// (`docker service update --host-add ...`) silently diverge from the stored
// config — the next console full-spec replace wipes them. service_diff makes
// the divergence visible field by field; service_adopt (server side) re-bases
// the stored config on the live spec via ReverseTranslate.

// DiffEntry is one field-level difference between the stored config and the
// live spec.
type DiffEntry struct {
	Path   string `json:"path"`   // config path, e.g. "service.hosts[0]"
	Stored string `json:"stored"` // config-store value; "(absent)" when missing
	Live   string `json:"live"`   // live value; "(absent)" when missing
}

// DiffResult is the DiffConfig RPC payload.
type DiffResult struct {
	Drifted  bool        `json:"drifted"`
	Entries  []DiffEntry `json:"entries,omitempty"`
	LiveYAML string      `json:"liveYaml,omitempty"`
}

// DiffConfig compares the stored config body against the live spec of the
// named service. Both sides are normalized through the same contract path
// (strict parse + defaults on the stored side, ReverseTranslate on the live
// side), so engine-side defaults never show up as phantom drift.
func (o *Orchestrator) DiffConfig(ctx context.Context, name string, storedBody []byte) (*DiffResult, error) {
	svc, err := o.cli.GetService(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("service %q: %w", name, err)
	}
	liveCfg, err := ReverseTranslateResolved(ctx, o.cli, svc)
	if err != nil {
		// Unmodelable live spec (fields outside the contract): report the
		// reverse failure as the drift instead of failing the whole call.
		return &DiffResult{
			Drifted: true,
			Entries: []DiffEntry{{Path: "(live spec)", Stored: "config-store snapshot", Live: "unmodelable by the contract: " + err.Error()}},
		}, nil
	}
	storedCfg, err := config.LoadBytes("deploy.yaml", storedBody)
	if err != nil {
		return nil, fmt.Errorf("stored config is invalid under the current contract: %w", err)
	}
	res := DiffConfigs(storedCfg, liveCfg)
	if y, merr := yaml.Marshal(liveCfg); merr == nil {
		res.LiveYAML = string(y)
	}
	return res, nil
}

// DiffConfigs compares two normalized Config objects field by field and
// returns the drift entries in stable path order.
//
// Equivalence is defined the same way the Update no-op guard defines it: both
// sides are round-tripped through the engine mapping (Translate → Reverse) so
// that unit/duration spellings (`1024M` ≡ `1Gi`, `60s` ≡ `1m0s`), engine-side
// defaults, and console-only blocks the engine never holds (monitoring) do not
// register as drift. Comparing the raw YAML text instead made service_diff
// report drift that a console save would treat as a no-op — the two used
// different equivalence notions, so the diff signal was not actionable.
func DiffConfigs(stored, live *config.Config) *DiffResult {
	if stored == nil || live == nil {
		return &DiffResult{Drifted: stored != live}
	}
	sm := toMap(canonicalConfig(stored))
	lm := toMap(canonicalConfig(live))
	var entries []DiffEntry
	diffMaps("", sm, lm, &entries)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return &DiffResult{Drifted: len(entries) > 0, Entries: entries}
}

// canonicalConfig round-trips a Config through the engine mapping so the diff
// compares deployed meaning, not text. Falls back to the input unchanged when
// the config is not translatable (the caller then still gets a best-effort
// textual diff rather than an error).
func canonicalConfig(c *config.Config) *config.Config {
	if c == nil {
		return c
	}
	spec, err := Translate(c)
	if err != nil {
		return c
	}
	back, err := ReverseTranslate(docker.Service{Spec: spec})
	if err != nil {
		return c
	}
	return back
}

// toMap round-trips a Config through canonical YAML so both sides compare as
// plain maps (identical struct types, defaults already applied).
func toMap(c *config.Config) map[string]any {
	b, err := yaml.Marshal(c)
	if err != nil {
		return nil
	}
	var m map[string]any
	if err := yaml.Unmarshal(b, &m); err != nil {
		return nil
	}
	return m
}

const absent = "(absent)"

// diffMaps recursively compares two decoded YAML maps, appending one entry per
// differing path. Scalars render as JSON; slices are compared element-wise so
// a single changed host reports as service.hosts[0], not the whole list.
func diffMaps(path string, stored, live any, out *[]DiffEntry) {
	switch sv := stored.(type) {
	case map[string]any:
		lm, _ := live.(map[string]any)
		if lm == nil {
			if live == nil {
				return // both nil maps
			}
			*out = append(*out, DiffEntry{Path: or(path, "(root)"), Stored: render(sv), Live: render(live)})
			return
		}
		for k, v := range sv {
			diffMaps(join(path, k), v, lm[k], out)
		}
		for k, v := range lm {
			if _, ok := sv[k]; !ok {
				diffMaps(join(path, k), nil, v, out)
			}
		}
	case []any:
		lv, _ := live.([]any)
		if lv == nil {
			if live == nil {
				return
			}
			*out = append(*out, DiffEntry{Path: path, Stored: render(sv), Live: render(live)})
			return
		}
		if len(sv) != len(lv) {
			// List length differs: report per-element up to the shorter length,
			// then the tail as a whole (keeps output readable for appends).
			n := len(sv)
			if len(lv) < n {
				n = len(lv)
			}
			for i := 0; i < n; i++ {
				diffMaps(fmt.Sprintf("%s[%d]", path, i), sv[i], lv[i], out)
			}
			if len(sv) > n {
				*out = append(*out, DiffEntry{Path: fmt.Sprintf("%s[%d..]", path, n), Stored: render(sv[n:]), Live: absent})
			} else {
				*out = append(*out, DiffEntry{Path: fmt.Sprintf("%s[%d..]", path, n), Stored: absent, Live: render(lv[n:])})
			}
			return
		}
		for i := range sv {
			diffMaps(fmt.Sprintf("%s[%d]", path, i), sv[i], lv[i], out)
		}
	default:
		if equalScalar(stored, live) {
			return
		}
		*out = append(*out, DiffEntry{Path: or(path, "(root)"), Stored: renderOpt(stored), Live: renderOpt(live)})
	}
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func or(path, def string) string {
	if path == "" {
		return def
	}
	return path
}

// equalScalar compares scalar leaves. Numbers compare numerically (int vs
// float64 noise from the YAML round-trip), everything else as strings.
func equalScalar(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	af, aIsNum := num(a)
	bf, bIsNum := num(b)
	if aIsNum && bIsNum {
		return af == bf
	}
	if aIsNum != bIsNum {
		return false
	}
	return render(a) == render(b)
}

func num(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

func render(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

// renderOpt renders a leaf; nil (missing key) becomes "(absent)".
func renderOpt(v any) string {
	if v == nil {
		return absent
	}
	return render(v)
}
