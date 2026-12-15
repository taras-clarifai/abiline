package server

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestSystemdInvocationRequiresAnEmptyServiceCgroup(t *testing.T) {
	const group = "system.slice/abiline.service"
	const membership = "1:name=systemd:/\n0::/" + group + "\n"
	const pid = "1234"
	id := strings.Repeat("a", 32)
	groups := fstest.MapFS{
		group + "/cgroup.procs": {Data: []byte(pid + "\n")},
	}
	if got := systemdInvocationInCgroup(groups, membership, pid, id); got != "/"+group+"\n"+id {
		t.Fatalf("verified systemd invocation: %q", got)
	}
	if got := systemdInvocationInCgroup(groups, "0::/session.scope\n", pid, id); got != "" {
		t.Fatalf("unexpected invocation for another unit: %q", got)
	}
	groups[group+"/cgroup.procs"].Data = []byte(pid + "\n4321\n")
	if got := systemdInvocationInCgroup(groups, membership, pid, id); got != "" {
		t.Fatalf("cgroup with another process was accepted: %q", got)
	}
	groups[group+"/cgroup.procs"].Data = []byte(pid + "\n")
	groups[group+"/child/cgroup.procs"] = &fstest.MapFile{Data: []byte("4321\n")}
	if got := systemdInvocationInCgroup(groups, membership, pid, id); got != "" {
		t.Fatalf("nested cgroup was accepted: %q", got)
	}
}
