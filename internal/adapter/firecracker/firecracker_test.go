package firecracker

import (
	"net/netip"
	"testing"
)

func TestAdapterClass(t *testing.T) {
	a := &Adapter{}
	if got, want := a.Class(), "logical-restore/own-kernel/self-hosted"; got != want {
		t.Fatalf("Class() = %q, want %q", got, want)
	}
}

func TestAllocateNetworkUsesSeparateSlash30Links(t *testing.T) {
	a := &Adapter{
		network: netip.MustParsePrefix("172.16.0.0/16"),
		used:    make(map[netip.Addr]bool),
	}

	first, err := a.allocateNetwork("0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.allocateNetwork("fedcba9876543210")
	if err != nil {
		t.Fatal(err)
	}

	if got, want := first.hostIP.String(), "172.16.0.1"; got != want {
		t.Fatalf("first host IP = %s, want %s", got, want)
	}
	if got, want := first.guestIP.String(), "172.16.0.2"; got != want {
		t.Fatalf("first guest IP = %s, want %s", got, want)
	}
	if got, want := first.mac, "06:00:ac:10:00:02"; got != want {
		t.Fatalf("first MAC = %s, want %s", got, want)
	}
	if got, want := second.hostIP.String(), "172.16.0.5"; got != want {
		t.Fatalf("second host IP = %s, want %s", got, want)
	}
	if got, want := second.guestIP.String(), "172.16.0.6"; got != want {
		t.Fatalf("second guest IP = %s, want %s", got, want)
	}
	if first.tap == second.tap {
		t.Fatalf("TAP names must be unique: %s", first.tap)
	}
}

func TestAllocateNetworkReusesReleasedLink(t *testing.T) {
	a := &Adapter{
		network: netip.MustParsePrefix("192.0.2.0/30"),
		used:    make(map[netip.Addr]bool),
	}
	first, err := a.allocateNetwork("0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.allocateNetwork("fedcba9876543210"); err == nil {
		t.Fatal("expected address exhaustion")
	}
	a.releaseNetwork(first.guestIP)
	if _, err := a.allocateNetwork("fedcba9876543210"); err != nil {
		t.Fatalf("expected released /30 link to be reusable: %v", err)
	}
}
