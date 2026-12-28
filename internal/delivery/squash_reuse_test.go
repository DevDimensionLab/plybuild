package delivery

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

func (f *fixture) integrateWithoutCheck(t *testing.T) string {
	t.Helper()
	squash, err := f.ports(t).Integrate("refs/heads/main", f.base, f.head, "Integrated locally")
	if err != nil {
		t.Fatal(err)
	}
	return squash
}

func TestAcceptChecksARecordedSquashThatNoCheckRunDocuments(t *testing.T) {
	t.Parallel()
	f := checkFixture(t)
	squash := f.integrateWithoutCheck(t)
	rec, err := f.accept(t, "hiq_1")
	if err != nil {
		t.Fatal(err)
	}
	if want := f.epic + " " + f.head + " " + squash; f.read(t, "checks") != want {
		t.Fatalf("check ran as %q, want once as %q", f.read(t, "checks"), want)
	}
	if rec.IntegratedOID != squash || rec.CheckedOID != f.head || f.integrations != 1 || run(t, f.remote, "rev-parse", "main") != squash {
		t.Fatalf("record %+v after %d integrations", rec, f.integrations)
	}
	f.requireCheckRun(t, CheckGreen, f.base, f.head)
}

func TestAcceptDoesNotInstallARecordedSquashWhoseCheckIsRed(t *testing.T) {
	t.Parallel()
	f := checkFixture(t)
	f.integrateWithoutCheck(t)
	write(t, filepath.Join(f.state, "check-fails"), "")
	_, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassCheckFailed)
	if f.read(t, "installs") != "" || run(t, f.remote, "rev-parse", "main") != f.base {
		t.Fatal("an unchecked squash was installed or pushed")
	}
	if _, err := Load(f.dir, "epic.repo"); err == nil {
		t.Fatal("an unchecked squash was recorded")
	}
	f.requireCheckRun(t, CheckRed, f.base, f.head)
}

func TestAcceptReusesARecordedSquashWithADocumentedGreenCheck(t *testing.T) {
	t.Parallel()
	f := checkFixture(t)
	p := f.ports(t)
	p.Journal = func(string, string, string, string) error { return errors.New("journal unavailable") }
	if _, err := Accept(f.input("hiq_1"), p); err == nil || f.integrations != 1 {
		t.Fatalf("interrupted run: %v after %d integrations", err, f.integrations)
	}
	rec, err := f.accept(t, "hiq_1")
	if err != nil || rec.Status != StatusInstalled || f.integrations != 1 || rec.IntegratedOID != f.squashes[0].SquashOID {
		t.Fatalf("continue %+v %v", rec, err)
	}
	if want := f.epic + " " + f.head + " " + f.base; f.read(t, "checks") != want {
		t.Fatalf("checks ran as %q, want once as %q", f.read(t, "checks"), want)
	}
}

func TestAcceptReusesARecordedSquashOnlyWhenItsLatestCheckRunIsGreen(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		results []string
		checked bool
	}{
		"green and then red":                    {[]string{CheckGreen, CheckRed}, true},
		"red and then green":                    {[]string{CheckRed, CheckGreen}, false},
		"green on another day and then timeout": {[]string{CheckGreen, CheckTimeout}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := checkFixture(t)
			for day, result := range tc.results {
				at := fmt.Sprintf("2026-12-%02dT12:00:00Z", 10+day)
				if err := logCheckRun(f.dir, CheckRun{RepoID: "repo", EpicID: "epic", BaseOID: f.base, CandidateOID: f.head, QueuedAt: at, StartedAt: at, EndedAt: at, Result: result}); err != nil {
					t.Fatal(err)
				}
			}
			f.integrateWithoutCheck(t)
			if _, err := f.accept(t, "hiq_1"); err != nil {
				t.Fatal(err)
			}
			if ran := f.read(t, "checks") != ""; ran != tc.checked {
				t.Fatalf("check ran %v after %v, want %v", ran, tc.results, tc.checked)
			}
		})
	}
}
