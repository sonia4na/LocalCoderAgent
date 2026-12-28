package netguard

import "testing"

func TestAuditOnlyChecksOwnedTCPAndRequiresBothProcesses(t *testing.T) {
	rows := parseNetstat(`TCP 127.0.0.1:8100 0.0.0.0:0 LISTENING 102
TCP 127.0.0.1:5100 127.0.0.1:8100 ESTABLISHED 101
TCP 192.0.2.1:5102 192.0.2.2:443 ESTABLISHED 103`, "101", "102")
	if err := checkRows(rows, "101", "102"); err != nil {
		t.Fatal(err)
	}
	if err := checkRows(rows[:1], "101", "102"); err == nil {
		t.Fatal("incomplete observation passed")
	}
	for _, endpoint := range []string{"0.0.0.0:8100", "[::]:8100", "192.0.2.1:8100", "unknown"} {
		rows[0].local = endpoint
		if err := checkRows(rows, "101", "102"); err == nil {
			t.Errorf("accepted listener %s", endpoint)
		}
	}
}

func TestAuditIPv6AndRemoteEndpoints(t *testing.T) {
	const out = "p101\nn[::1]:5100->[::1]:8100\np102\nn[::1]:8100\n"
	if err := checkRows(parseLsof(out), "101", "102"); err != nil {
		t.Fatal(err)
	}
	if err := checkRows(parseLsof(out+"n[::1]:9000->[2001:db8::1]:443\n"), "101", "102"); err == nil {
		t.Fatal("accepted external peer")
	}
}
