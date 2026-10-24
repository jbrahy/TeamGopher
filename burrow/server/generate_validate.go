package server

// ValidateGenerate checks a generate request the way StartGenerate does,
// before anything is written. Every failure wraps ErrInvalid. The command
// line uses it so both entry points share one set of rules.
func ValidateGenerate(in GenerateInput) error { return validateGenerate(in) }
