package cli

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/ctrliq/stratum/internal/certs"
	"github.com/ctrliq/stratum/internal/interrupt"
	"github.com/ctrliq/stratum/internal/k8sutil"
	"github.com/ctrliq/stratum/internal/netcfg"
	"github.com/ctrliq/stratum/internal/nodestate"
	"github.com/ctrliq/stratum/internal/pki"
	"github.com/ctrliq/stratum/internal/usercert"
	"github.com/ctrliq/stratum/internal/version"
)

func userCertDeps() (usercert.Deps, error) {
	cs, err := k8sutil.AdminClientset()
	if err != nil {
		return usercert.Deps{}, err
	}
	return usercert.Deps{
		Client:             cs,
		EtcdAcceptsRoot:    func(ctx context.Context) ([]string, error) { return certs.EtcdAcceptsRootClients(ctx, cs) },
		RotationInProgress: func(ctx context.Context) (string, error) { return certs.CARotationInProgress(ctx, cs) },
		Fence:              func() (*k8sutil.MaintenanceLease, error) { return k8sutil.MaintenanceFence(cs) },
		Trust: func() ([]byte, error) {
			ca, _, err := pki.ReadRootTrust()
			return ca, err
		},
		ServingCert: readServingCert,
		Now:         time.Now,
		Wait:        3 * time.Minute,
	}, nil
}

func readServingCert() (*x509.Certificate, error) {
	p := filepath.Join(version.PKIDir, "apiserver.crt")
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errors.New("this node has no apiserver certificate; run the command on a control plane")
	}
	if err != nil {
		return nil, err
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, fmt.Errorf("%s is not PEM", p)
	}
	return x509.ParseCertificate(blk.Bytes)
}

// userServerURL is the cluster's VIP, else this node's address, as a user's kubeconfig names it.
func userServerURL(server string) (string, error) {
	if server != "" {
		return server, nil
	}
	ip, err := nodestate.NodeIP()
	if err != nil {
		return "", err
	}
	url, err := netcfg.GrantServerURL(ip)
	if err != nil {
		return "", fmt.Errorf("no address for a user's kubeconfig: %w. Name one with --server https://<address>:6443", err)
	}
	return url, nil
}

func newCertsIssueUserCommand() *cobra.Command {
	var r usercert.Request
	cmd := &cobra.Command{
		Use:   "issue-user",
		Short: "Issue a named person a client certificate and kubeconfig",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if r.TTL == 0 {
				return errors.New("--ttl is required, for example --ttl 720h")
			}
			server, err := userServerURL(r.Server)
			if err != nil {
				return err
			}
			r.Server = server
			r.IssuedBy = os.Getenv("SUDO_USER")
			d, err := userCertDeps()
			if err != nil {
				return err
			}
			ctx, stop := interrupt.DerivedContext(cmd.Context())
			defer stop()
			got, err := usercert.Issue(ctx, d, r)
			if err != nil {
				return err
			}
			printIssued(cmd.OutOrStdout(), got, r)
			return nil
		},
	}
	cmd.Flags().StringVar(&r.Name, "name", "", "the person's user name, the certificate's CN")
	cmd.Flags().StringArrayVar(&r.Groups, "group", nil, "a group for the certificate's O; repeat for more")
	cmd.Flags().DurationVar(&r.TTL, "ttl", 0, "how long the certificate lives, at most the cluster maximum and never over 8760h")
	cmd.Flags().StringVar(&r.Out, "out", "", "absolute path of the kubeconfig to create; it must not exist")
	cmd.Flags().StringVar(&r.Server, "server", "", "apiserver URL for the kubeconfig (default: the VIP, else this node's address)")
	cmd.Flags().BoolVar(&r.AllowSharedGroup, "allow-shared-group", false, "allow a group another person's live certificate carries")
	for _, f := range []string{"name", "out"} {
		_ = cmd.MarkFlagRequired(f)
	}
	return cmd
}

func printIssued(w io.Writer, got *usercert.Issued, r usercert.Request) {
	for _, warn := range got.Warnings {
		fmt.Fprintf(w, "warning: %s\n", warn)
	}
	fmt.Fprintf(w, "issued %s (serial %s), valid until %s, recorded as kube-system/%s\n",
		got.Name, got.Serial, got.NotAfter.UTC().Format(time.RFC3339), got.Record)
	fmt.Fprintf(w, "wrote %s (mode 0600). Hand it to %s over a channel only they can read.\n", r.Out, got.Name)
	fmt.Fprintf(w, "grant rights to the user name, for example:\n  sudo /usr/local/bin/stratum kubectl create clusterrolebinding %s --clusterrole view --user %s\n",
		shellQuote(got.Name+"-view"), shellQuote(got.Name))
}

func newCertsListUsersCommand() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "list-users",
		Short: "List the client certificates issued to people",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := userCertDeps()
			if err != nil {
				return err
			}
			rows, err := usercert.List(cmd.Context(), d)
			if err != nil {
				return err
			}
			printUserRows(cmd.OutOrStdout(), rows, all)
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "include expired certificates")
	return cmd
}

func printUserRows(w io.Writer, rows []usercert.Row, all bool) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tGROUPS\tEXPIRES\tSTATE\tRECORD\tISSUED BY")
	for _, r := range rows {
		if r.State == usercert.StateExpired && !all {
			continue
		}
		expires := "-"
		if !r.NotAfter.IsZero() {
			expires = r.NotAfter.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", dash(r.Name), dash(strings.Join(r.Groups, ",")), expires, r.State, dash(r.Record), dash(r.IssuedBy))
	}
	_ = tw.Flush()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
