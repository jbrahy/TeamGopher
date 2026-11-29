package gate

import (
	"os"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/sandbox"
)

// TestSandboxGateExactAndAmbiguous runs the rounding twins through the real sandbox: the ambiguous case by the
// cross-check and the distinguished case as a hit of the requested twin only. Box only.
func TestSandboxGateExactAndAmbiguous(t *testing.T) {
	if os.Getenv("BURROW_SANDBOX_TESTS") != "1" {
		t.Skip("needs BURROW_SANDBOX_TESTS=1")
	}
	r := sandbox.Runner{Timeout: 30 * time.Second}
	t.Run("ambiguous", func(t *testing.T) { twinsAmbiguous(t, r) })
	t.Run("distinguished", func(t *testing.T) { twinsDistinguished(t, r) })
}
