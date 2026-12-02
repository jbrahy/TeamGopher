// Package langs is the registry of language plug-ins.
package langs

import (
	"errors"
	"fmt"
	"sort"

	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/plugin/jscode"
	"github.com/TeamGopher/burrow/plugin/perlcode"
	"github.com/TeamGopher/burrow/plugin/phpcode"
	"github.com/TeamGopher/burrow/plugin/pycode"
	"github.com/TeamGopher/burrow/plugin/rustcode"
	"github.com/TeamGopher/burrow/plugin/tscode"
)

// Default is the language used when a request names none.
const Default = "go"

// ErrUnknownLanguage is matched by errors.Is when Get is given an unregistered name.
var ErrUnknownLanguage = errors.New("unknown language")

// registry must never hold "vectors": it is a URL suffix.
var registry = map[string]plugin.Language{
	"go":         gocode.Lang{},
	"javascript": jscode.Lang{},
	"perl":       perlcode.Lang{},
	"php":        phpcode.Lang{},
	"python":     pycode.Lang{},
	"rust":       rustcode.Lang{},
	"typescript": tscode.Lang{},
}

// Get returns the language registered under name.
func Get(name string) (plugin.Language, error) {
	l, ok := registry[name]
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownLanguage, name)
	}
	return l, nil
}

// Names returns the registered language names, sorted.
func Names() []string {
	names := make([]string, 0, len(registry))
	for n := range registry {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
