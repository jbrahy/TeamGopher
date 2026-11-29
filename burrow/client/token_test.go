package client

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTokenType(t *testing.T) {
	tk := *newToken("secret-value-1234567890")
	for _, f := range []string{"%v", "%+v", "%#v", "%s", "%q", "%d", "%x"} {
		for _, arg := range []any{tk, &tk, []token{tk}, struct{ T token }{tk}, map[string]token{"a": tk}} {
			if out := fmt.Sprintf(f, arg); strings.Contains(out, "secret-value") {
				t.Errorf("%s of %T leaks: %s", f, arg, out)
			}
		}
	}
	if tk.String() != "[redacted]" || tk.GoString() != "[redacted]" || fmt.Sprint(tk) != "[redacted]" {
		t.Error("token does not print [redacted]")
	}
	if got := tk.redact("a secret-value-1234567890 b secret-value-1234567890"); got != "a [redacted] b [redacted]" {
		t.Errorf("redact: %q", got)
	}
	if got := (token{}).redact("unchanged"); got != "unchanged" {
		t.Errorf("empty token redact: %q", got)
	}
}

func TestReadTokenFile(t *testing.T) {
	dir := t.TempDir()
	body := "SECRETSECRETSECRETSECRETSECRETSECRET1"
	write := func(name, content string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ok := write("ok", body+"\n", 0o600)
	got, err := ReadTokenFile(ok)
	if err != nil || got != body {
		t.Fatalf("0600: %q %v", got, err)
	}
	if got, err := ReadTokenFile(write("ok640", body, 0o640)); err != nil || got != body {
		t.Fatalf("0640 without newline: %q %v", got, err)
	}
	if got, err := ReadTokenFile(write("ok400", body+"\n", 0o400)); err != nil || got != body {
		t.Fatalf("0400: %q %v", got, err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(ok, link); err != nil {
		t.Fatal(err)
	}
	failures := map[string]string{
		"symlink":       link,
		"mode 0644":     write("m644", body, 0o644),
		"mode 0602":     write("m602", body, 0o602),
		"mode 0604":     write("m604", body, 0o604),
		"directory":     dir,
		"missing":       filepath.Join(dir, "nope"),
		"two newlines":  write("nl2", body+"\n\n", 0o600),
		"crlf":          write("crlf", body+"\r\n", 0o600),
		"too short":     write("short", "SECRETSHORT", 0o600),
		"has a space":   write("space", body+" x", 0o600),
		"over 4096":     write("big", strings.Repeat("S", 4097), 0o600),
		"empty":         write("empty", "", 0o600),
		"only newline":  write("onlynl", "\n", 0o600),
		"4096 + newlin": write("bigl", strings.Repeat("S", 4096)+"\n\n", 0o600),
	}
	for name, p := range failures {
		got, err := ReadTokenFile(p)
		if err == nil {
			t.Errorf("%s accepted", name)
			continue
		}
		if got != "" {
			t.Errorf("%s returned a value with the error", name)
		}
		if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: error contains the content: %v", name, err)
		}
		if name == "symlink" && !strings.Contains(err.Error(), "symlink") {
			t.Errorf("symlink refused for the wrong reason: %v", err)
		}
		if name != "directory" && name != "missing" && !strings.Contains(err.Error(), filepath.Base(p)) {
			t.Errorf("%s: error does not name the path: %v", name, err)
		}
	}
	// A 4096 byte token with one newline is allowed.
	if got, err := ReadTokenFile(write("max", strings.Repeat("S", 4096)+"\n", 0o600)); err != nil || len(got) != 4096 {
		t.Errorf("max: %d %v", len(got), err)
	}
}

func TestNewFromTokenFile(t *testing.T) {
	var auth string
	c0, tok, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		writeJSON(w, 404, env("not_found", "no"))
	})
	_ = c0
	p := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srvURL := c0.base.String()
	c, err := NewFromTokenFile(srvURL, p)
	if err != nil {
		t.Fatal(err)
	}
	c.Vectors(context.Background(), keyVal)
	if auth != "Bearer "+tok {
		t.Fatal("token file value not used")
	}
	if _, err := NewFromTokenFile(srvURL, p+".missing"); err == nil {
		t.Fatal("missing file accepted")
	}
	if _, err := NewFromTokenFile("http://example.com", p); err == nil {
		t.Fatal("bad url accepted")
	}
}

// TestTokenNeverPrinted pushes the client and every kind of failure through every fmt verb.
func TestTokenNeverPrinted(t *testing.T) {
	var tok string
	var mode atomicMode
	c, tk, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch mode.get() {
		case "echo":
			writeJSON(w, 401, env("unauthorized", "bad credentials "+auth+" and "+strings.TrimPrefix(auth, "Bearer ")))
		case "badbody":
			writeJSON(w, 200, `{"status":"`+auth+`","`+auth+`":1}`)
		case "badenv":
			writeJSON(w, 400, `{"error":{"code":"`+strings.TrimPrefix(auth, "Bearer ")+`","message":"x"}}`)
		}
	}, WithBackoff())
	tok = tk
	ctx := context.Background()
	var errs []error
	for _, m := range []string{"echo", "badbody", "badenv"} {
		mode.set(m)
		errs = append(errs, c.Health(ctx))
		_, e := c.Lookup(ctx, testContract, "")
		errs = append(errs, e)
		_, e = c.GetFunction(ctx, keyVal, "go")
		errs = append(errs, e)
	}
	mode.set("echo")
	var e *Error
	_, err := c.Vectors(ctx, keyVal)
	if !asError(err, &e) || !strings.Contains(e.Message, "[redacted]") || strings.Contains(e.Message, tok) {
		t.Fatalf("echoed token not redacted: %v", err)
	}
	for _, f := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		for _, arg := range []any{c, *c, c.tok, &c.tok, c.base} {
			if out := fmt.Sprintf(f, arg); strings.Contains(out, tok) {
				t.Errorf("%s of %T leaks the token", f, arg)
			}
		}
		for i, err := range errs {
			if err == nil {
				t.Errorf("error %d is nil", i)
				continue
			}
			if out := fmt.Sprintf(f, err); strings.Contains(out, tok) {
				t.Errorf("%s of error %d leaks the token: %s", f, i, out)
			}
		}
	}
}
