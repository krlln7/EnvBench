package scenario

import (
	"fmt"
	"os"
	"strings"
	"time"

	"envbench/internal/adapter"
	"envbench/internal/checker"

	"gopkg.in/yaml.v3"
)

type Scenario struct {
	ID      string       `yaml:"id"`
	Adapter string       `yaml:"adapter"`
	State   State        `yaml:"state"`
	Config  Config       `yaml:"config"`
	Run     ScenarioSpec `yaml:"scenario"`
	Repeat  int          `yaml:"repeats"`
}

type ScenarioSpec struct {
	Kind   string    `yaml:"name"` // s1, s2, ...
	Params yaml.Node `yaml:"params"`
}

type State struct {
	ID      string `yaml:"logical_id"`
	Kind    string `yaml:"kind"`
	Locator string `yaml:"locator"`
}

type Config struct {
	DBVersion string `yaml:"db_version"`
	Resources struct {
		CPU   int `yaml:"cpu"`
		RAMGB int `yaml:"ram_gb"`
	} `yaml:"resources"`
	Mode      string `yaml:"mode"`
	Isolation string `yaml:"isolation"`
	TimeoutS  int    `yaml:"timeout_s"`
}

func Load(path string) (Scenario, error) {
	var s Scenario
	b, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	if err := yaml.Unmarshal(b, &s); err != nil {
		return s, err
	}
	if s.Repeat == 0 {
		s.Repeat = 1
	}
	if s.State.Locator != "" {
		var missing string
		s.State.Locator = os.Expand(s.State.Locator, func(key string) string {
			value, ok := os.LookupEnv(key)
			if !ok || value == "" {
				missing = key
				return ""
			}
			return value
		})
		if missing != "" {
			return s, fmt.Errorf("scenario %q: environment variable %s required by state.locator is not set", s.ID, missing)
		}
	}
	return s, nil
}

func (s Scenario) ToEnvSpec() adapter.EnvSpec {
	return adapter.EnvSpec{
		State: adapter.StateRef{
			ID:      s.State.ID,
			Kind:    s.State.Kind,
			Locator: s.State.Locator,
		},
		Config: adapter.CreateConfig{
			DBVersion: s.Config.DBVersion,
			Resources: adapter.ResourceLimits{
				CPU: s.Config.Resources.CPU,
				RAM: s.Config.Resources.RAMGB,
			},
			Isolation: s.Config.Isolation,
			Mode:      s.Config.Mode,
			Timeout:   time.Duration(s.Config.TimeoutS) * time.Second,
		},
	}
}

// recordReport keeps the overall verdict and the three checker levels in the
// machine-readable result so pilot tables can show exactly what was compared.
func recordReport(checks map[string]string, prefix string, report checker.Report) {
	checks[prefix] = report.Verdict
	for _, level := range []string{"L1", "L2", "L3"} {
		if detail, ok := report.Levels[level]; ok {
			checks[prefix+"_"+level] = detail.Status
			if len(detail.Diffs) > 0 {
				encoded, _ := yaml.Marshal(detail.Diffs)
				checks[prefix+"_"+level+"_diffs"] = strings.TrimSpace(string(encoded))
			}
		}
	}
}

// recordReference states which reference source was used for correctness
// validation. "adapter_native" is not a cross-adapter baseline.
func recordReference(checks map[string]string, reference adapter.EnvHandle) {
	if source := reference.AdapterState["reference_source"]; source != "" {
		checks["reference_source"] = source
	}
	if envName := reference.AdapterState["reference_env"]; envName != "" {
		checks["reference_env"] = envName
	}
	if referenceID := reference.AdapterState["reference_id"]; referenceID != "" {
		checks["reference_id"] = referenceID
	}
}
