package gocode

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

// Lang is the Go language plug-in.
type Lang struct{}

// Name returns "go".
func (Lang) Name() string { return "go" }

// BodyFile returns the file name the body is stored under.
func (Lang) BodyFile() string { return "body.go" }

// Lint applies the defense-in-depth body checks without a container.
func (Lang) Lint(body []byte) error { return checkBody(body) }

// Generate returns the Go project that runs body against the contract.
func (Lang) Generate(c contract.Contract, body []byte) (plugin.Project, error) {
	return Generate(c, body)
}

// Spec returns the container run settings for Go projects.
func (Lang) Spec() plugin.RunSpec {
	return plugin.RunSpec{
		Image:     "localhost/burrow-go:1",
		Script:    "go build -o /tmp/h . || exit 97; exec /tmp/h",
		Env:       []string{"GOCACHE=/tmp/gocache", "GOFLAGS=-mod=mod", "GOPROXY=off", "CGO_ENABLED=0"},
		Timeout:   90 * time.Second,
		Memory:    "512m",
		TmpfsSize: "256m",
	}
}

// Conventions returns the In and Out types, the Run signature and the Fail
// rule that a Go body must follow for the contract.
func (Lang) Conventions(c contract.Contract) (string, error) {
	data, err := buildData(c)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("type In struct {\n")
	for _, f := range data.Inputs {
		tag, err := strconv.Unquote(f.Tag)
		if err != nil {
			return "", fmt.Errorf("input tag: %w", err)
		}
		fmt.Fprintf(&b, "\t%s %s `%s`\n", f.Field, f.Type, tag)
	}
	b.WriteString("}\n\ntype Out struct {\n")
	for i, o := range data.Outputs {
		fmt.Fprintf(&b, "\tR%d %s\n", i, o)
	}
	b.WriteString("}\n\nfunc Run(in In) (Out, error)\n")
	if len(data.Failures) > 0 {
		b.WriteString("\nReport a contract failure by returning Fail(FailXxx) with one of these constants:\n")
		for _, f := range data.Failures {
			fmt.Fprintf(&b, "\t%s = %s\n", f.Const, f.Value)
		}
	} else {
		b.WriteString("\nThe contract declares no failures; do not call Fail.\n")
	}
	return b.String(), nil
}
