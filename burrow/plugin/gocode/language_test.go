package gocode

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

var _ plugin.Language = Lang{}

func TestLangImplementsLanguage(t *testing.T) {
	var l plugin.Language = Lang{}
	if l.Name() != "go" || l.BodyFile() != "body.go" {
		t.Fatalf("got %q %q", l.Name(), l.BodyFile())
	}
	if err := l.Lint([]byte("package main\nfunc Run(in In) (Out, error) { return Out{}, nil }\n")); err != nil {
		t.Fatal(err)
	}
	if err := l.Lint([]byte("package main\n")); err == nil {
		t.Fatal("want lint error")
	}
}

func TestLangSpecIsLegacy(t *testing.T) {
	want := plugin.RunSpec{
		Image:     "localhost/burrow-go:1",
		Script:    "go build -o /tmp/h . || exit 97; exec /tmp/h",
		Env:       []string{"GOCACHE=/tmp/gocache", "GOFLAGS=-mod=mod", "GOPROXY=off", "CGO_ENABLED=0"},
		Timeout:   90 * time.Second,
		Memory:    "512m",
		TmpfsSize: "256m",
	}
	if got := (Lang{}).Spec(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if plugin.CompileExit != 97 {
		t.Fatal("compile exit changed")
	}
}

func TestLangGenerateAndConventions(t *testing.T) {
	c := contract.Contract{Verb: "Trim", Object: "String.Whitespace", Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"string"}, Failures: []string{"bad"}}
	body := []byte("package main\nfunc Run(in In) (Out, error) { return Out{}, nil }\n")
	p, err := (Lang{}).Generate(c, body)
	if err != nil || string(p.Files["body.go"]) != string(body) {
		t.Fatalf("generate: %v", err)
	}
	conv, err := (Lang{}).Conventions(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"type In struct", "Text string", "type Out struct", "R0 string", "func Run(in In) (Out, error)", "Fail(FailXxx)", "FailBad = \"bad\"", "`json:\"text\"`"} {
		if !strings.Contains(conv, s) {
			t.Fatalf("conventions missing %q:\n%s", s, conv)
		}
	}
}
