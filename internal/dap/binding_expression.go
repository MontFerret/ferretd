package dap

import (
	"strings"

	apidebugger "github.com/MontFerret/api/debugger"
	"github.com/MontFerret/ferretd/internal/language"
)

// Host binding names are display strings. Emit a direct expression only when
// the complete spelling denotes a plain binding in the selected frame.
func bindingExpression(variable apidebugger.Variable) string {
	name := variable.Name
	if variable.Param {
		var found bool

		name, found = strings.CutPrefix(name, "@")
		if !found {
			return ""
		}
	}

	if !language.IsPlainIdentifier(name) {
		return ""
	}

	return variable.Name
}
