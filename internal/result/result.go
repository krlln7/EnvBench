package result

type Result struct {
	ScenarioID     string            `json:"scenario_id"`
	LogicalStateID string            `json:"logical_state_id"`
	StateKind      string            `json:"state_kind"`
	Adapter        string            `json:"adapter"`
	AdapterVersion string            `json:"adapter_version,omitempty"`
	Verdict        string            `json:"verdict"` // admitted, correctness_failure, creation_failure, execution_failure
	ExecutionError string            `json:"execution_error,omitempty"`
	Checks         map[string]string `json:"checks"`
	Metrics        map[string]any    `json:"metrics,omitempty"`
	RepeatIndex    int               `json:"repeat_index,omitempty"`
	Runs           []Result          `json:"runs,omitempty"`
}
