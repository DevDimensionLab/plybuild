package procenv

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/testutil"
)

func TestMain(m *testing.M) { os.Exit(testutil.Isolate(m)) }

func TestStateRoot(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	override := filepath.Join(base, "xdg")
	fallback := filepath.Join(home, ".local", "state")
	homeError := errors.New("home unavailable")
	for _, tc := range []struct {
		name, xdg, want string
		absolute        bool
		homeErr         error
		wantErr         error
	}{
		{name: "absolute override skips home", xdg: override, want: override, absolute: true, homeErr: homeError},
		{name: "relative override allowed", xdg: "state", want: "state", homeErr: homeError},
		{name: "relative override rejected", xdg: "state", want: fallback, absolute: true},
		{name: "unset override", want: fallback},
		{name: "home error with relative fallback", want: filepath.Join(".local", "state"), homeErr: homeError, wantErr: homeError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, err := StateRoot(func(key string) string {
				if key != "XDG_STATE_HOME" {
					t.Fatalf("unexpected lookup %q", key)
				}
				return tc.xdg
			}, func() (string, error) {
				if tc.homeErr != nil {
					return "", tc.homeErr
				}
				return home, nil
			}, tc.absolute)
			if root != tc.want || !errors.Is(err, tc.wantErr) {
				t.Fatalf("StateRoot = (%q, %v), want (%q, %v)", root, err, tc.want, tc.wantErr)
			}
		})
	}
}
