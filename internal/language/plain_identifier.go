package language

import (
	"regexp"
	"slices"
	"strings"

	"github.com/MontFerret/ferret/v2/pkg/compiler"
)

var (
	plainIdentifier = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	syntaxWords     = compiler.SyntaxWords()
)

// IsPlainIdentifier reports whether a spelling can be used as a bare FQL
// identifier. Language words, including contextual ones, are excluded.
func IsPlainIdentifier(name string) bool {
	if !plainIdentifier.MatchString(name) {
		return false
	}

	_, word := slices.BinarySearchFunc(syntaxWords, strings.ToUpper(name), func(info compiler.SyntaxWordInfo, spelling string) int {
		return strings.Compare(info.Spelling, spelling)
	})

	return !word
}
