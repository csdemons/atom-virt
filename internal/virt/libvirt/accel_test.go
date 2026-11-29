package libvirt

import "testing"

func TestHasVirtualizationFlag(t *testing.T) {
	intel := "processor\t: 0\nflags\t\t: fpu vme de pse tsc msr pae mce vmx smx est\n"
	amd := "processor\t: 0\nflags\t\t: fpu vme de pse tsc msr svm npt\n"
	wsl := "processor\t: 0\nflags\t\t: fpu vme de pse tsc msr pae mce cx8 apic sep\n"

	if !hasVirtualizationFlag(intel) {
		t.Fatal("vmx must be recognised")
	}
	if !hasVirtualizationFlag(amd) {
		t.Fatal("svm must be recognised")
	}
	if hasVirtualizationFlag(wsl) {
		t.Fatal("a CPU without vmx/svm cannot run KVM, whatever /dev/kvm says")
	}
	if hasVirtualizationFlag("") {
		t.Fatal("empty cpuinfo must not claim virtualization")
	}
	// A flag that merely contains "svm" as a substring must not match.
	if hasVirtualizationFlag("flags\t\t: fpu svm-disabled vmxoff\n") {
		t.Fatal("substring matches are not flags")
	}
}
