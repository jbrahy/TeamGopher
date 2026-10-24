package server

import (
	"fmt"
	"sort"
	"strings"

	"github.com/TeamGopher/burrow/plugin"
)

// language returns the plug-in registered under name, or an error wrapping
// ErrInvalid.
func (s *Service) language(name string) (plugin.Language, error) {
	l, err := s.langFn(name)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return l, nil
}

// LangNames returns the language names the service accepts.
func (s *Service) LangNames() []string { return s.langNames() }

// langNamer is implemented by an API that can list its language names.
type langNamer interface{ LangNames() []string }

// splitLangSuffix splits rest into the key text and the language it ends
// with, trying the longest names first. ok is false when no name matches.
func splitLangSuffix(rest string, names []string) (key, lang string, ok bool) {
	sorted := append([]string(nil), names...)
	sort.Slice(sorted, func(i, j int) bool { return len(sorted[i]) > len(sorted[j]) })
	for _, n := range sorted {
		if k, found := strings.CutSuffix(rest, "/"+n); found {
			return k, n, true
		}
	}
	return "", "", false
}
