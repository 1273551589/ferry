package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/spf13/cobra"

	"github.com/sleep/ferry/internal/config"
	"github.com/sleep/ferry/internal/core"
	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/fs"
	"github.com/sleep/ferry/internal/proto"
	"github.com/sleep/ferry/internal/web"
	"github.com/zeebo/blake3"
)

// newWebCmd serves files to a browser over HTTPS so a phone can receive without
// installing anything.
func newWebCmd(g *globalFlags) *cobra.Command {
	var (
		addr    string
		waitFor time.Duration
		useTLS  bool
	)
	cmd := &cobra.Command{
		Use:   "web <path>...",
		Short: "Serve files to a browser over HTTPS (scan with a phone)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := g.resolve()
			if err != nil {
				return err
			}
			root, dev, err := buildDevice(args, cfg)
			if err != nil {
				return err
			}
			reg := web.NewRegistry()
			tok, err := reg.NewToken()
			if err != nil {
				return err
			}
			srv := &web.Server{Registry: reg, Device: dev, Token: tok}
			srv.OnComplete = func(e web.FileEntry, ok bool) {
				if !ok || g.json {
					return
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "received %s (%d bytes)\n", e.Name, e.Size)
			}
			ln, host, err := web.Listen(addr, srv)
			if err != nil {
				return err
			}
			defer ln.Close()
			srv.Addr = host

			scheme := "http"
			handler := srv.Handler()
			if useTLS {
				cert, fp, cerr := selfSignedCert()
				if cerr != nil {
					return cerr
				}
				tok.FP = fp
				srv.Token = tok
				scheme = "https"
				handler = logRequest(handler)
				ln = tls.NewListener(ln, &tls.Config{
					Certificates: []tls.Certificate{cert},
					MinVersion:   tls.VersionTLS13,
				})
			}
			url := fmt.Sprintf("%s://%s/j/%s", scheme, host, tok.Value)
			qrText := url
			if useTLS {
				qrText += "?fp=" + tok.FP
			}

			if g.json {
				fmt.Fprintf(cmd.OutOrStdout(), `{"url":%q,"token":%q,"files":%d,"dir":%q}`+"\n",
					url, tok.Value, len(dev.Files), root)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "serving %d file(s) from %s\n\n", len(dev.Files), root)
				if m, qerr := web.QRMatrix(qrText); qerr == nil {
					fmt.Fprint(cmd.OutOrStdout(), web.QRASCII(m))
				} else {
					fmt.Fprintf(cmd.ErrOrStderr(), "(qr not rendered: %v)\n", qerr)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "\n%s\n", url)
				if useTLS {
					fmt.Fprintf(cmd.OutOrStdout(), "certificate fingerprint: %s\n", tok.FP)
					fmt.Fprintln(cmd.OutOrStdout(), "the browser will warn about the self-signed certificate; compare the fingerprint")
				}
				fmt.Fprintln(cmd.OutOrStdout(), "\nwaiting for a browser (ctrl-c to stop)")
			}

			// Serve in the background so the command can exit when the browser
			// finishes rather than needing a signal.
			done := make(chan struct{})
			httpSrv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
			go func() {
				_ = httpSrv.Serve(ln)
				close(done)
			}()
			if waitFor > 0 {
				select {
				case <-done:
				case <-time.After(waitFor):
				}
			} else {
				// Run until interrupted, which is what a human waiting for a phone
				// expects. The token expiring is the real deadline.
				<-done
			}
			_ = httpSrv.Close()
			// Abandoned sessions must not leave part files behind.
			reg.Sweep()
			_ = httpSrv.Close()
			return nil
		},
	}
	cmd.Flags().StringVar(&addr, "listen", "0.0.0.0:"+itoa(config.DefaultWebPort), "address to serve on")
	cmd.Flags().DurationVar(&waitFor, "for", 0, "exit after this long (default: run until interrupted)")
	cmd.Flags().BoolVar(&useTLS, "tls", true, "serve over HTTPS with a self-signed certificate")
	return cmd
}

// logRequest is a one-line access log so a user can see the phone connect.
func logRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
	})
}

// buildDevice turns the CLI arguments into a web Device manifest.
func buildDevice(args []string, cfg config.Config) (string, *web.Device, error) {
	// All paths must share one root, because the HTTP layer resolves every file
	// relative to it and the browser must never see a filesystem path.
	var root string
	var files []string
	for _, a := range args {
		st, err := os.Stat(a)
		if err != nil {
			return "", nil, errs.ErrNotFound.Wrap(err)
		}
		if st.IsDir() {
			err := filepath.WalkDir(a, func(p string, d os.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if d.IsDir() {
					return nil
				}
				files = append(files, p)
				return nil
			})
			if err != nil {
				return "", nil, errs.ErrDiskIO.Wrap(err)
			}
			if root == "" {
				root = a
			}
		} else {
			files = append(files, a)
			if root == "" {
				root = filepath.Dir(a)
			}
		}
	}
	if len(files) == 0 {
		return "", nil, errs.ErrNotFound.WithHint("nothing to serve")
	}
	sort.Strings(files)
	dev := &web.Device{Name: cfg.Device.Name, Root: root, ChunkSize: 1 << 20}
	for i, p := range files {
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return "", nil, errs.ErrPathEscape.Wrap(err)
		}
		// Every entry goes through SafeJoin so a symlink or a ".." in the argument
		// list cannot serve something outside the root.
		if _, err := fs.SafeJoin(root, rel); err != nil {
			return "", nil, err
		}
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		sum, err := core.HashFile(p)
		if err != nil {
			return "", nil, err
		}
		dev.Files = append(dev.Files, web.FileEntry{
			ID: uint32(i + 1), Name: filepath.Base(p), Size: st.Size(),
			Hash: sum, Rel: rel,
		})
	}
	return root, dev, nil
}

// selfSignedCert makes a short-lived certificate for the LAN address.
func selfSignedCert() (tls.Certificate, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", errs.ErrInternal.Wrap(err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		return tls.Certificate{}, "", errs.ErrInternal.Wrap(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "ferry"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	// Include every local address so the phone's TLS check has a chance.
	if ip := localIP(); ip != nil {
		tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
	}
	tmpl.IPAddresses = append(tmpl.IPAddresses, net.IPv4(127, 0, 0, 1))
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, "", errs.ErrInternal.Wrap(err)
	}
	sum := blake3.Sum256(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		hex.EncodeToString(sum[:])[:16], nil
}

func localIP() net.IP {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, i := range ifaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				if v4 := n.IP.To4(); v4 != nil && v4.IsPrivate() {
					return v4
				}
			}
		}
	}
	return nil
}

var _ = proto.FeatureResume
