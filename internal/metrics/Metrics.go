package metrics

const (
	MetricTimeToReady         = "time_to_ready_ms"
	MetricTimeToReadyN        = "time_to_ready_n_ms"
	MetricPreparationCost     = "preparation_cost_ms"
	MetricRestoreTime         = "restore_time_ms"
	MetricRestartTime         = "restart_time_ms"
	MetricReuseCost           = "reuse_cost"
	MetricTTRPerCopy          = "ttr_per_copy_ns" // map[int][]int64
	MetricTTRByN              = "ttr_by_n_ns"     // map[int]int64
	MetricDegradationRatio    = "degradation_ratio"
	MetricTTRs                = "ttrs_ns"              // []int64
	MetricReclamationTimes    = "reclamation_times_ns" // []int64
	MetricPreparationCostList = "preparation_costs_ns" // []int64
	MetricStddevTTR           = "stddev_ttr_ns"
	MetricStateLoadTime       = "state_load_time_ms"
)
