package bench

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPSI(t *testing.T) {
	p := filepath.Join(t.TempDir(), "io")
	os.WriteFile(p, []byte("some avg10=31.50 avg60=20.00 avg300=9.00 total=123\nfull avg10=12.25 avg60=8.00 avg300=3.00 total=45\n"), 0o644)
	some, full := psi(p)
	if some == nil || *some != 31.5 || full == nil || *full != 12.25 {
		t.Fatalf("io: %v %v", some, full)
	}
	os.WriteFile(p, []byte("some avg10=1.00 avg60=0 avg300=0 total=0\n"), 0o644) // kernels before 5.13 have no "full" for cpu
	if some, full := psi(p); some == nil || *some != 1 || full != nil {
		t.Fatalf("some only: %v %v", some, full)
	}
	if some, full := psi(filepath.Join(t.TempDir(), "none")); some != nil || full != nil {
		t.Fatal("no PSI: nil")
	}
}
