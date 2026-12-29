//go:build !windows

package deploytests

import (
	"os/exec"
	"strings"
	"testing"
)

// TestLightsail runs lightsail_test.py, the cases for lightsail/box.py,
// lightsail/on_box.py and deploy/lightsail/GUIDE.md (PATCHES §155), one Go subtest
// per case. AWS, ssh and the boxes are lightsail_world.py's stand-ins, which
// reach nothing outside the case's own folder.
func TestLightsail(t *testing.T) {
	if testing.Short() {
		t.Skip("not with -short: minutes of whole moves on stand-ins")
	}
	names, err := exec.Command("python3", "lightsail_test.py", "--names").Output()
	if err != nil {
		t.Fatalf("list the cases: %v", err)
	}
	cases := strings.Fields(string(names))
	if len(cases) < 20 {
		t.Fatalf("found %d cases in lightsail_test.py, want 20 or more: %v", len(cases), cases)
	}
	slots := make(chan struct{}, 4)
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			slots <- struct{}{}
			defer func() { <-slots }()
			out, err := exec.Command("python3", "lightsail_test.py", "Kit."+name).CombinedOutput()
			if err != nil || !strings.Contains(string(out), "Ran 1 test") {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
}
