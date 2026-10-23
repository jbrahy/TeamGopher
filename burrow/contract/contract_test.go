package contract

import (
	"os"
	"strings"
	"testing"
)

func validContract() Contract {
	return Contract{
		Verb:     "Retry",
		Object:   "HTTP.Request",
		Inputs:   []Param{{Name: "req", Type: "string"}},
		Outputs:  []string{"int64"},
		Effects:  []string{"network"},
		Traits:   []string{"idempotent only"},
		Failures: []string{"timeout"},
	}
}

func TestLoadRetryA(t *testing.T) {
	f, err := os.Open("testdata/retry_a.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c, err := Load(f)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Verb != "Retry" || len(c.Inputs) != 2 {
		t.Errorf("unexpected contract: %+v", c)
	}
}

func TestLoadTrailingData(t *testing.T) {
	const obj = `{"verb":"A","object":"B"}`
	tests := []struct {
		name, json string
		wantErr    bool
	}{
		{"trailing garbage", obj + " garbage", true},
		{"second object", obj + obj, true},
		{"second object after newline", obj + "\n" + obj, true},
		{"trailing newline", obj + "\n", false},
		{"trailing whitespace", obj + " \t\r\n  ", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(strings.NewReader(tt.json))
			if tt.wantErr != (err != nil) {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "unexpected data after json object") {
				t.Errorf("error %q lacks trailing-data message", err)
			}
		})
	}
}

func TestLoadRejects(t *testing.T) {
	tests := []struct {
		name, json, want string
	}{
		{"unknown field", `{"verb":"A","object":"B","bogus":1}`, "bogus"},
		{"malformed", `{`, ""},
		{"invalid contract", `{"verb":"","object":"B"}`, "verb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(strings.NewReader(tt.json))
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not mention %q", err, tt.want)
			}
		})
	}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Contract)
		want   string // empty means valid
	}{
		{"valid", func(c *Contract) {}, ""},
		{"empty collections", func(c *Contract) { c.Inputs, c.Outputs, c.Effects, c.Traits, c.Failures = nil, nil, nil, nil, nil }, ""},
		{"verb empty", func(c *Contract) { c.Verb = "" }, "verb"},
		{"verb blank", func(c *Contract) { c.Verb = "  \t" }, "verb"},
		{"verb slash", func(c *Contract) { c.Verb = "b/c" }, "verb"},
		{"verb space", func(c *Contract) { c.Verb = "a b" }, "verb"},
		{"verb newline", func(c *Contract) { c.Verb = "x\nobject:y" }, "verb"},
		{"verb at", func(c *Contract) { c.Verb = "x@y" }, "verb"},
		{"verb digit start", func(c *Contract) { c.Verb = "1get" }, "verb"},
		{"verb mixed case ok", func(c *Contract) { c.Verb = "Retry" }, ""},
		{"verb underscore ok", func(c *Contract) { c.Verb = "get_all" }, ""},
		{"verb trimmed ok", func(c *Contract) { c.Verb = " get " }, ""},
		{"object empty", func(c *Contract) { c.Object = "" }, "object"},
		{"object empty segment", func(c *Contract) { c.Object = "HTTP..Request" }, "object"},
		{"object trailing dot", func(c *Contract) { c.Object = "HTTP." }, "object"},
		{"object digit start", func(c *Contract) { c.Object = "HTTP.2x" }, "object"},
		{"object bad char", func(c *Contract) { c.Object = "HTTP.Re-quest" }, "object"},
		{"object single segment", func(c *Contract) { c.Object = "Request" }, ""},
		{"input name empty", func(c *Contract) { c.Inputs[0].Name = "" }, "inputs"},
		{"input type invalid", func(c *Contract) { c.Inputs[0].Type = "nope" }, "inputs"},
		{"input type empty", func(c *Contract) { c.Inputs[0].Type = "" }, "inputs"},
		{"input name duplicate", func(c *Contract) {
			c.Inputs = []Param{{Name: "Req", Type: "string"}, {Name: "req", Type: "int64"}}
		}, "inputs"},
		{"output type invalid", func(c *Contract) { c.Outputs = []string{"string", "nope"} }, "outputs"},
		{"effect unknown", func(c *Contract) { c.Effects = []string{"teleport"} }, "effects"},
		{"effect case-insensitive", func(c *Contract) { c.Effects = []string{"NETWORK", "Fs", "db", "clock", "random", "env", "process"} }, ""},
		{"trait blank", func(c *Contract) { c.Traits = []string{"ok", "   "} }, "traits"},
		{"trait comma", func(c *Contract) { c.Traits = []string{"a,b"} }, "traits"},
		{"trait newline", func(c *Contract) { c.Traits = []string{"a\nfailures:x"} }, "traits"},
		{"trait carriage return", func(c *Contract) { c.Traits = []string{"a\rb"} }, "traits"},
		{"trait control char", func(c *Contract) { c.Traits = []string{"a\x01b"} }, "traits"},
		{"trait tab ok", func(c *Contract) { c.Traits = []string{"a\tb"} }, ""},
		{"trait separators only", func(c *Contract) { c.Traits = []string{" _-\t"} }, "traits"},
		{"failure empty", func(c *Contract) { c.Failures = []string{""} }, "failures"},
		{"failure bad chars", func(c *Contract) { c.Failures = []string{"time out"} }, "failures"},
		{"failure digit start", func(c *Contract) { c.Failures = []string{"1timeout"} }, "failures"},
		{"failure trimmed ok", func(c *Contract) { c.Failures = []string{"  timeout "} }, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validContract()
			tt.mutate(&c)
			err := c.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not mention %q", err, tt.want)
			}
		})
	}
}
