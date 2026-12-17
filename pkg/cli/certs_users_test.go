package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/ctrliq/stratum/internal/usercert"
)

func TestCertsHasTheUserCommands(t *testing.T) {
	for _, name := range []string{"issue-user", "list-users"} {
		c, _, err := newCertsCommand().Find([]string{name})
		if err != nil {
			t.Errorf("stratum certs %s: %v", name, err)
		} else if c.Name() != name {
			t.Errorf("stratum certs %s: found %q", name, c.Name())
		}
	}
}

func TestIssueUserNeedsATTL(t *testing.T) {
	cmd := newCertsCommand()
	cmd.SetArgs([]string{"issue-user", "--name", "alice", "--out", "/tmp/alice.kubeconfig"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err == nil || err.Error() != "--ttl is required, for example --ttl 720h" {
		t.Errorf("issue-user without --ttl: %v, want the --ttl refusal", err)
	}
}

func TestPrintIssuedPrintsEachWarningFirst(t *testing.T) {
	var b bytes.Buffer
	printIssued(&b, &usercert.Issued{
		Name: "bob", Serial: "1f", NotAfter: time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC),
		Record: "stratum-user-cert-0123456789abcdef", Warnings: []string{"the group \"dev\" is shared"},
	}, usercert.Request{Out: "/root/bob.kubeconfig"})
	want := "warning: the group \"dev\" is shared\n" +
		"issued bob (serial 1f), valid until 2027-01-01T12:00:00Z, recorded as kube-system/stratum-user-cert-0123456789abcdef\n" +
		"wrote /root/bob.kubeconfig (mode 0600). Hand it to bob over a channel only they can read.\n" +
		"grant rights to the user name, for example:\n" +
		"  sudo /usr/local/bin/stratum kubectl create clusterrolebinding 'bob-view' --clusterrole view --user 'bob'\n"
	if b.String() != want {
		t.Errorf("printIssued:\n%s\nwant:\n%s", b.String(), want)
	}
}

func TestPrintIssuedQuotesTheNameInTheGrantHint(t *testing.T) {
	var b bytes.Buffer
	printIssued(&b, &usercert.Issued{Name: "o'neil $(id) x", Serial: "1f", Record: "r"}, usercert.Request{Out: "/root/x"})
	want := `clusterrolebinding 'o'"'"'neil $(id) x-view' --clusterrole view --user 'o'"'"'neil $(id) x'` + "\n"
	if !strings.HasSuffix(b.String(), want) {
		t.Errorf("printIssued:\n%s\nwant it to end with:\n%s", b.String(), want)
	}
}

func TestPrintUserRowsHidesExpiredUnlessAll(t *testing.T) {
	at := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	rows := []usercert.Row{
		{Name: "alice", Groups: []string{"a", "b"}, NotAfter: at, State: usercert.StateValid, Record: "stratum-user-cert-1", IssuedBy: "ops"},
		{Name: "carol", NotAfter: at, State: usercert.StateExpired, Record: "stratum-user-cert-2"},
		{Record: "stratum-user-cert-broken", State: usercert.StateUnreadable},
	}
	var b bytes.Buffer
	printUserRows(&b, rows, false)
	want := []string{
		"NAME   GROUPS  EXPIRES               STATE       RECORD                    ISSUED BY",
		"alice  a,b     2027-01-01T12:00:00Z  valid       stratum-user-cert-1       ops",
		"-      -       -                     unreadable  stratum-user-cert-broken  -",
	}
	if got := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n"); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("list-users:\n%s\nwant:\n%s", b.String(), strings.Join(want, "\n"))
	}
	b.Reset()
	printUserRows(&b, rows, true)
	if !strings.Contains(b.String(), "carol  -       2027-01-01T12:00:00Z  expired     stratum-user-cert-2       -\n") {
		t.Errorf("list-users --all has no expired carol row:\n%s", b.String())
	}
}
