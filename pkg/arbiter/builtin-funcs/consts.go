package funcs

import "github.com/GuanceCloud/platypus/pkg/engine/runtimev2"

const (
	PDQLCli      runtimev2.TaskP = "P_DQL_API"
	PHTTPClient  runtimev2.TaskP = "P_HTTP_CLIENT"
	PStdout      runtimev2.TaskP = "P_STDOUT"
	PTrigger     runtimev2.TaskP = "P_TRIGGER"
	PGeoIPDB     runtimev2.TaskP = "P_GEO_IPDB"
	PCallFunc    runtimev2.TaskP = "P_CALL_FUNC"
	POptions     runtimev2.TaskP = "P_OPTIONS"
	PLogWriter   runtimev2.TaskP = "P_LOG_WRITER"
	PExecContext runtimev2.TaskP = "P_EXEC_CONTEXT"
	PSession     runtimev2.TaskP = "P_DECISION_SESSION"
	PClock       runtimev2.TaskP = "P_CLOCK"
	PMemBudget   runtimev2.TaskP = "P_MEM_BUDGET"
)
