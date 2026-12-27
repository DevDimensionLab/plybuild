package cmd

import (
	"errors"

	"github.com/spf13/pflag"
)

// flagErrorDetail names the flag a pflag parse error concerns. The value and
// the raw argument are left out, since they may hold paths or secrets.
func flagErrorDetail(err error) string {
	var notExist *pflag.NotExistError
	var valueRequired *pflag.ValueRequiredError
	var invalidValue *pflag.InvalidValueError
	var invalidSyntax *pflag.InvalidSyntaxError
	switch {
	case errors.As(err, &notExist) && notExist.GetSpecifiedShortnames() != "":
		return "unknown shorthand flag: -" + notExist.GetSpecifiedName()[:1]
	case errors.As(err, &notExist):
		return "unknown flag: --" + notExist.GetSpecifiedName()
	case errors.As(err, &valueRequired) && valueRequired.GetSpecifiedShortnames() != "":
		return "flag needs an argument: -" + valueRequired.GetSpecifiedName()[:1]
	case errors.As(err, &valueRequired):
		return "flag needs an argument: --" + valueRequired.GetSpecifiedName()
	case errors.As(err, &invalidValue):
		return "invalid value for --" + invalidValue.GetFlag().Name
	case errors.As(err, &invalidSyntax):
		return "bad flag syntax"
	}
	return "invalid flag"
}
