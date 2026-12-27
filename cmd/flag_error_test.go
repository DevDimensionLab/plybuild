package cmd

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// flagErrorDetail names the flag a parse error concerns and never repeats the
// value or the raw argument the caller gave.
func TestFlagErrorDetailNamesTheFlagButNotTheValue(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"unknown long flag":       {[]string{"--secret=/abs/path"}, "unknown flag: --secret"},
		"unknown shorthand":       {[]string{"-qsecret"}, "unknown shorthand flag: -q"},
		"invalid value":           {[]string{"--count", "/abs/path"}, "invalid value for --count"},
		"missing value":           {[]string{"--count"}, "flag needs an argument: --count"},
		"missing shorthand value": {[]string{"-c"}, "flag needs an argument: -c"},
		"bad syntax":              {[]string{"---/abs/path"}, "bad flag syntax"},
	} {
		t.Run(name, func(t *testing.T) {
			var got error
			c := &cobra.Command{Use: "x", SilenceErrors: true, SilenceUsage: true, RunE: func(*cobra.Command, []string) error { return nil }}
			c.Flags().IntP("count", "c", 0, "")
			c.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
				got = errors.New(flagErrorDetail(err))
				return got
			})
			c.SetOut(io.Discard)
			c.SetErr(io.Discard)
			c.SetArgs(tc.args)
			_ = c.Execute()
			if got == nil || got.Error() != tc.want || strings.Contains(got.Error(), "/abs/path") {
				t.Fatalf("detail = %v, want %q", got, tc.want)
			}
		})
	}
	if got := flagErrorDetail(errors.New("raw /abs/path")); got != "invalid flag" {
		t.Fatalf("other error: %q", got)
	}
}
