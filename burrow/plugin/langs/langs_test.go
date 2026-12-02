package langs

import (
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/catalog"
)

func TestGetGo(t *testing.T) {
	l, err := Get("go")
	if err != nil {
		t.Fatal(err)
	}
	if l.Name() != "go" || l.BodyFile() != "body.go" || Default != "go" {
		t.Fatalf("got %q %q %q", l.Name(), l.BodyFile(), Default)
	}
}

func TestGetUnknown(t *testing.T) {
	_, err := Get("cobol")
	if err == nil || !errors.Is(err, ErrUnknownLanguage) || !strings.Contains(err.Error(), `unknown language "cobol"`) {
		t.Fatalf("got %v", err)
	}
}

func TestNamesSorted(t *testing.T) {
	n := Names()
	if len(n) == 0 || !sort.StringsAreSorted(n) {
		t.Fatalf("got %v", n)
	}
	for _, name := range n {
		if _, err := Get(name); err != nil {
			t.Fatalf("Get(%q): %v", name, err)
		}
	}
}

func TestNoReservedName(t *testing.T) {
	for _, name := range Names() {
		if name == "vectors" {
			t.Fatal("vectors is reserved as a URL suffix")
		}
	}
	if _, err := Get("vectors"); err == nil {
		t.Fatal("vectors must not resolve")
	}
}

func TestNamesMatchCatalogPattern(t *testing.T) {
	for _, name := range Names() {
		if !catalog.ValidLang(name) {
			t.Errorf("language %q does not match the catalog language pattern", name)
		}
	}
}

func TestRegistryHasPython(t *testing.T) {
	l, err := Get("python")
	if err != nil {
		t.Fatal(err)
	}
	if l.Name() != "python" || l.BodyFile() != "body.py" || Default != "go" {
		t.Fatalf("got %q %q", l.Name(), l.BodyFile())
	}
	found := false
	for _, n := range Names() {
		found = found || n == "python"
	}
	if !found {
		t.Fatalf("Names() = %v", Names())
	}
}

func TestRegistryHasPhp(t *testing.T) {
	l, err := Get("php")
	if err != nil {
		t.Fatal(err)
	}
	if l.Name() != "php" || l.BodyFile() != "body.php" {
		t.Fatalf("got %q %q", l.Name(), l.BodyFile())
	}
	found := false
	for _, n := range Names() {
		found = found || n == "php"
	}
	if !found {
		t.Fatalf("Names() = %v", Names())
	}
}

func TestRegistryHasPerl(t *testing.T) {
	l, err := Get("perl")
	if err != nil {
		t.Fatal(err)
	}
	if l.Name() != "perl" || l.BodyFile() != "body.pl" {
		t.Fatalf("got %q %q", l.Name(), l.BodyFile())
	}
	found := false
	for _, n := range Names() {
		found = found || n == "perl"
	}
	if !found {
		t.Fatalf("Names() = %v", Names())
	}
}

func TestRegistryHasTypeScript(t *testing.T) {
	l, err := Get("typescript")
	if err != nil {
		t.Fatal(err)
	}
	if l.Name() != "typescript" || l.BodyFile() != "body.ts" || l.Spec().Image != "localhost/burrow-typescript:1" {
		t.Fatalf("got %q %q %q", l.Name(), l.BodyFile(), l.Spec().Image)
	}
	found := false
	for _, n := range Names() {
		found = found || n == "typescript"
	}
	if !found {
		t.Fatalf("Names() = %v", Names())
	}
}

func TestRegistryHasJavaScript(t *testing.T) {
	l, err := Get("javascript")
	if err != nil {
		t.Fatal(err)
	}
	if l.Name() != "javascript" || l.BodyFile() != "body.js" || l.Spec().Image != "localhost/burrow-javascript:1" {
		t.Fatalf("got %q %q %q", l.Name(), l.BodyFile(), l.Spec().Image)
	}
	found := false
	for _, n := range Names() {
		found = found || n == "javascript"
	}
	if !found {
		t.Fatalf("Names() = %v", Names())
	}
}

func TestRegistryHasRust(t *testing.T) {
	l, err := Get("rust")
	if err != nil {
		t.Fatal(err)
	}
	if l.Name() != "rust" || l.BodyFile() != "body.rs" {
		t.Fatalf("got %q %q", l.Name(), l.BodyFile())
	}
	found := false
	for _, n := range Names() {
		found = found || n == "rust"
	}
	if !found {
		t.Fatalf("Names() = %v", Names())
	}
}
