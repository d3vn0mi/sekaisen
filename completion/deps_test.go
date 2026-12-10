package completion_test

import (
	"os/exec"
	"strings"
	"testing"
)

// TestStageToolsStayLight: a host that embeds the stage tools links the
// engine, not serve, its gateway adapter or the PostgreSQL store. The
// operator tools, which need serve, live in completion/operator.
func TestStageToolsStayLight(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	banned := []string{
		"github.com/d3vn0mi/sekaisen/serve",
		"github.com/d3vn0mi/sekaisen/adapter/openclaw",
		"github.com/d3vn0mi/sekaisen/store/pgstore",
		"github.com/jackc/pgx",
	}
	deps := strings.Fields(string(out))
	if len(deps) == 0 {
		t.Fatal("go list named no package")
	}
	for _, dep := range deps {
		for _, b := range banned {
			if dep == b || strings.HasPrefix(dep, b+"/") {
				t.Errorf("completion links %s", dep)
			}
		}
	}
}
