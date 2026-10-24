package generate

import (
	"testing"

	"github.com/TeamGopher/burrow/translate"
)

func TestMaxCodeBytesMatchesTranslate(t *testing.T) {
	if MaxCodeBytes != translate.MaxCodeBytes {
		t.Fatalf("generate.MaxCodeBytes %d != translate.MaxCodeBytes %d", MaxCodeBytes, translate.MaxCodeBytes)
	}
}
