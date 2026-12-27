package runner

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestCompareOriginRefs(t *testing.T) {
	const main = "refs/remotes/origin/main"
	const head = "refs/remotes/origin/HEAD"
	old, tip := strings.Repeat("a", 40), strings.Repeat("b", 40)
	local := main + " " + old + "\n" + head + " " + main
	remote := main + "/v2 " + tip + "\n" + head + " " + main + "/v2"
	diff, err := compareOriginRefs(local, remote)
	if err != nil {
		t.Fatal(err)
	}
	if diff.prune != "delete "+main+"\n" || diff.updates != "update "+main+"/v2 "+tip+"\n" || diff.head != main+"/v2" ||
		!slices.Equal(diff.tips, []string{tip}) || !slices.Equal(diff.previous, []string{old}) {
		t.Fatalf("unexpected changes: %+v", diff)
	}
	for _, invalid := range []string{
		"refs/heads/main " + tip,
		main + " invalid",
		head + " " + main,
		head + " refs/heads/main",
	} {
		if _, err := compareOriginRefs(local, invalid); !errors.Is(err, ErrSubmodules) {
			t.Errorf("accepted %q: %v", invalid, err)
		}
	}
}
