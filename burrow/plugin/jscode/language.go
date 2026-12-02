// Package jscode is the JavaScript language plug-in. Bodies are plain
// JavaScript and run on Deno with the harness, the lint plug-in and the value
// mapping of package tscode, whose JavaScript dialect does the work.
package jscode

import (
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/tscode"
)

// Lang is the JavaScript language plug-in. Bodies run on Deno.
type Lang struct{}

// Name returns "javascript".
func (Lang) Name() string { return "javascript" }

// BodyFile returns the file name the body is stored under.
func (Lang) BodyFile() string { return tscode.JavaScript.BodyFile() }

// Lint applies the line-based body checks without a container.
func (Lang) Lint(body []byte) error { return tscode.JavaScript.Lint(body) }

// Generate returns the JavaScript project that runs body against the contract:
// body.js (the body verbatim), lint.js, deno.json, burrow.d.ts, sig.ts (which
// checks run against the contract signature) and harness.js.
func (Lang) Generate(c contract.Contract, body []byte) (plugin.Project, error) {
	return tscode.JavaScript.Generate(c, body)
}

// Spec returns the container run settings for JavaScript projects.
func (Lang) Spec() plugin.RunSpec {
	return plugin.RunSpec{
		Image:     "localhost/burrow-javascript:1",
		Script:    tscode.JavaScript.Script(),
		Env:       tscode.JavaScript.Env(),
		Timeout:   60 * time.Second,
		Memory:    "512m",
		TmpfsSize: "128m",
	}
}

// Conventions returns the run signature, the Fail rule and the language rules
// that a JavaScript body must follow for the contract.
func (Lang) Conventions(c contract.Contract) (string, error) {
	return tscode.JavaScript.Conventions(c)
}
