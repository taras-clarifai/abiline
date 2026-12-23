package common

import (
	"path"
	"strings"
)

const (
	EndpointEvents        = "/events"
	EndpointTasksInit     = "/tasks/init"
	EndpointTasksRun      = "/tasks/run"
	EndpointTasks         = "/tasks"
	EndpointTasksControl  = "/tasks/control"
	EndpointTasksFinalize = "/tasks/finalize"
)

func ValidateUnixSocketPath(name string) bool {
	return path.IsAbs(name) && name != "/" && path.Clean(name) == name && !strings.ContainsRune(name, 0)
}
