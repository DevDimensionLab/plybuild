package machine

import "testing"

func TestCPUTimeReadsTheKernelCounters(t *testing.T) {
	first, err := system{}.CPUTime()
	if err != nil || first.BusySeconds <= 0 {
		t.Fatalf("%+v %v", first, err)
	}
	second, err := system{}.CPUTime()
	if err != nil || second.BusySeconds < first.BusySeconds {
		t.Fatalf("counters went back: %+v then %+v (%v)", first, second, err)
	}
}
