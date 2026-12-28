// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Command fakes stands in for the outside services `make rehearse` must not
// reach: GitHub Releases, Sigstore's cosign and OpenRouter. It never runs on
// a box and is never embedded in the lens binary; rehearse/rehearse.sh builds
// it for one rehearsal and throws it away.
//
//	fakes keygen  -out DIR                     a throwaway ed25519 signing key (DIR/signing.key, DIR/signing.pub)
//	fakes release -dir DIR -tag T -commit C -bin LENS -key K [-identity I] [-issuer O] [-layout 2|0]
//	                                           one release as GitHub serves it: lens-linux-amd64,
//	                                           release.json, SHA256SUMS and their .sigstore.json bundles
//	fakes sign    -key K [-identity I] [-issuer O] FILE
//	                                           FILE.sigstore.json, a signature by identity I
//	fakes verify-blob --bundle B --certificate-identity I --certificate-oidc-issuer O [--trusted-root R] FILE
//	                                           cosign's command line: exit 0 only for a bundle signed
//	                                           by the key built in (-ldflags -X main.trustedKey=...)
//	fakes serve   -addr 127.0.0.1:PORT -dir DIR
//	                                           the release server: GET of files under DIR, loopback only
//	fakes model   -addr 127.0.0.1:443 -ca-out FILE [-host openrouter.ai]
//	                                           a fake OpenRouter over TLS with its own CA, answering
//	                                           chat completions (research text, tool calls) and /models
//
// The release scripts verify with "cosign verify-blob" and pin the cosign
// binary by SHA-256 (scripts/cosign.lock). The rehearsal builds this program
// with the run's public key built in, pins that build in the rehearsal's copy
// of cosign.lock, and signs every release with the matching private key: the
// scripts' real download, pin, signature, sums, tag, commit and layout checks
// all run, against a key that exists only for one run.
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// trustedKey is the base64 ed25519 public key verify-blob accepts, set at
// build time with -ldflags "-X main.trustedKey=...". Empty: verify-blob
// refuses everything.
var trustedKey string

// DefaultIdentity and DefaultIssuer are the signer the release scripts
// require (scripts/lib/release.sh, install.sh). Rehearsal bundles name them
// so the scripts' own identity check runs unchanged.
const (
	DefaultIdentity = "https://github.com/ElcanoTek/lens/.github/workflows/release.yml@refs/heads/main"
	DefaultIssuer   = "https://token.actions.githubusercontent.com"
	bundleKind      = "lens-rehearsal-bundle-v1"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: fakes keygen|release|sign|verify-blob|serve|model ...")
		return 2
	}
	var err error
	switch args[0] {
	case "keygen":
		err = cmdKeygen(args[1:], stdout)
	case "release":
		err = cmdRelease(args[1:])
	case "sign":
		err = cmdSign(args[1:])
	case "verify-blob":
		err = cmdVerifyBlob(args[1:])
	case "serve":
		err = cmdServe(args[1:], stderr)
	case "model":
		err = cmdModel(args[1:], stderr)
	default:
		err = fmt.Errorf("unknown command %q", args[0])
	}
	if err != nil {
		fmt.Fprintf(stderr, "fakes %s: %v\n", args[0], err)
		return 1
	}
	return 0
}

// ---- signing ---------------------------------------------------------------

// Bundle is the rehearsal's stand-in for a Sigstore bundle: the signer's
// identity and issuer, the file's digest, and an ed25519 signature over all
// three.
type Bundle struct {
	Kind      string `json:"kind"`
	Identity  string `json:"identity"`
	Issuer    string `json:"issuer"`
	SHA256    string `json:"sha256"`
	Signature string `json:"signature"`
}

func signedMessage(identity, issuer, digest string) []byte {
	return []byte(bundleKind + "\n" + identity + "\n" + issuer + "\n" + digest + "\n")
}

func fileDigest(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // G304: the rehearsal names the file it signs or checks
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SignFile writes path.sigstore.json, a bundle for path by identity/issuer.
func SignFile(priv ed25519.PrivateKey, identity, issuer, path string) error {
	digest, err := fileDigest(path)
	if err != nil {
		return err
	}
	b := Bundle{
		Kind: bundleKind, Identity: identity, Issuer: issuer, SHA256: digest,
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, signedMessage(identity, issuer, digest))),
	}
	out, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return os.WriteFile(path+".sigstore.json", append(out, '\n'), 0o644) //nolint:gosec // G306: release files are public
}

// VerifyFile is verify-blob's check: the bundle must be signed by pub, name
// identity and issuer exactly, and carry path's digest.
func VerifyFile(pub ed25519.PublicKey, bundlePath, identity, issuer, path string) error {
	raw, err := os.ReadFile(bundlePath) //nolint:gosec // G304: cosign's --bundle argument
	if err != nil {
		return err
	}
	var b Bundle
	if err := json.Unmarshal(raw, &b); err != nil {
		return fmt.Errorf("bundle %s does not parse: %w", bundlePath, err)
	}
	if b.Kind != bundleKind {
		return fmt.Errorf("bundle %s is not a rehearsal bundle", bundlePath)
	}
	sig, err := base64.StdEncoding.DecodeString(b.Signature)
	if err != nil || !ed25519.Verify(pub, signedMessage(b.Identity, b.Issuer, b.SHA256), sig) {
		return errors.New("signature does not verify against the trusted key")
	}
	if b.Identity != identity {
		return fmt.Errorf("certificate identity %q does not match %q", b.Identity, identity)
	}
	if b.Issuer != issuer {
		return fmt.Errorf("certificate issuer %q does not match %q", b.Issuer, issuer)
	}
	digest, err := fileDigest(path)
	if err != nil {
		return err
	}
	if digest != b.SHA256 {
		return errors.New("file digest does not match the signed digest")
	}
	return nil
}

func readPrivateKey(path string) (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the run's own key file
	if err != nil {
		return nil, err
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("%s is not a base64 ed25519 seed", path)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func cmdKeygen(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	out := fs.String("out", "", "directory for signing.key and signing.pub")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("-out is required")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	if err := os.WriteFile(filepath.Join(*out, "signing.key"), []byte(base64.StdEncoding.EncodeToString(priv.Seed())+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*out, "signing.pub"), []byte(pubB64+"\n"), 0o644); err != nil { //nolint:gosec // G306: a public key
		return err
	}
	fmt.Fprintln(stdout, pubB64)
	return nil
}

func cmdSign(args []string) error {
	fs := flag.NewFlagSet("sign", flag.ContinueOnError)
	key := fs.String("key", "", "signing.key from keygen")
	identity := fs.String("identity", DefaultIdentity, "certificate identity to sign as")
	issuer := fs.String("issuer", DefaultIssuer, "OIDC issuer to sign as")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("one FILE is required")
	}
	priv, err := readPrivateKey(*key)
	if err != nil {
		return err
	}
	return SignFile(priv, *identity, *issuer, fs.Arg(0))
}

// cmdVerifyBlob takes cosign's flags (both --flag value and --flag=value).
func cmdVerifyBlob(args []string) error {
	fs := flag.NewFlagSet("verify-blob", flag.ContinueOnError)
	bundle := fs.String("bundle", "", "")
	identity := fs.String("certificate-identity", "", "")
	issuer := fs.String("certificate-oidc-issuer", "", "")
	fs.String("trusted-root", "", "accepted and ignored: the trusted key is built in")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || *bundle == "" || *identity == "" || *issuer == "" {
		return errors.New("usage: verify-blob --bundle B --certificate-identity I --certificate-oidc-issuer O FILE")
	}
	raw, err := base64.StdEncoding.DecodeString(trustedKey)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return errors.New("no trusted key was built in (-ldflags -X main.trustedKey=...)")
	}
	return VerifyFile(ed25519.PublicKey(raw), *bundle, *identity, *issuer, fs.Arg(0))
}

// ---- releases --------------------------------------------------------------

// ReleaseSpec is one release as release.yml publishes it.
type ReleaseSpec struct {
	Tag, Commit, Binary string
	Layout              int // 2 writes "layout": 2; 0 leaves it out (a release from before the release folders)
	Identity, Issuer    string
}

// WriteRelease writes spec's release files into dir, as release.yml does:
// release.json, SHA256SUMS over the binaries and release.json, and a bundle
// for SHA256SUMS and each binary. Only amd64 is built; the arm64 entry
// repeats it so the sums list both names as a real release does.
func WriteRelease(priv ed25519.PrivateKey, dir string, spec ReleaseSpec) error {
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: served to the box
		return err
	}
	bin, err := os.ReadFile(spec.Binary)
	if err != nil {
		return err
	}
	for _, name := range []string{"lens-linux-amd64", "lens-linux-arm64"} {
		if err := os.WriteFile(filepath.Join(dir, name), bin, 0o644); err != nil { //nolint:gosec // G306: release files are public
			return err
		}
	}
	sum := sha256.Sum256(bin)
	digest := hex.EncodeToString(sum[:])
	layout := ""
	if spec.Layout != 0 {
		layout = fmt.Sprintf(", \"layout\": %d", spec.Layout)
	}
	relJSON := fmt.Sprintf("{\"schema\": 1, \"tag\": %q, \"version\": %q, \"commit\": %q, \"built_at\": %q, \"binaries\": {\"lens-linux-amd64\": %q, \"lens-linux-arm64\": %q}%s}\n",
		spec.Tag, strings.TrimPrefix(spec.Tag, "v"), spec.Commit, time.Now().UTC().Format(time.RFC3339), digest, digest, layout)
	if err := os.WriteFile(filepath.Join(dir, "release.json"), []byte(relJSON), 0o644); err != nil { //nolint:gosec // G306: release files are public
		return err
	}
	relSum := sha256.Sum256([]byte(relJSON))
	sums := fmt.Sprintf("%s  lens-linux-amd64\n%s  lens-linux-arm64\n%s  release.json\n", digest, digest, hex.EncodeToString(relSum[:]))
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums), 0o644); err != nil { //nolint:gosec // G306: release files are public
		return err
	}
	for _, name := range []string{"lens-linux-amd64", "lens-linux-arm64", "SHA256SUMS"} {
		if err := SignFile(priv, spec.Identity, spec.Issuer, filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

func cmdRelease(args []string) error {
	fs := flag.NewFlagSet("release", flag.ContinueOnError)
	dir := fs.String("dir", "", "folder to write the release files into")
	var spec ReleaseSpec
	fs.StringVar(&spec.Tag, "tag", "", "release tag (vYYYY.MM.DD.N)")
	fs.StringVar(&spec.Commit, "commit", "", "40-hex commit release.json names")
	fs.StringVar(&spec.Binary, "bin", "", "the lens binary")
	fs.IntVar(&spec.Layout, "layout", 2, "2, or 0 for a release from before the release folders")
	fs.StringVar(&spec.Identity, "identity", DefaultIdentity, "signer identity")
	fs.StringVar(&spec.Issuer, "issuer", DefaultIssuer, "signer issuer")
	key := fs.String("key", "", "signing.key from keygen")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" || spec.Tag == "" || spec.Commit == "" || spec.Binary == "" {
		return errors.New("-dir, -tag, -commit and -bin are required")
	}
	priv, err := readPrivateKey(*key)
	if err != nil {
		return err
	}
	return WriteRelease(priv, *dir, spec)
}

// ---- release server --------------------------------------------------------

func loopbackOnly(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("refusing to listen on %s: loopback only", addr)
	}
	return nil
}

// ReleaseHandler serves GET requests for files under dir: the rehearsal
// points LENS_RELEASE_BASE_URL, LENS_RELEASE_LATEST_URL and LENS_COSIGN_URL
// at it. The box changes what it serves by changing the files (a new
// latest.json, a tampered binary).
func ReleaseHandler(dir string) http.Handler {
	files := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r) // no directory listings
			return
		}
		files.ServeHTTP(w, r)
	})
}

func cmdServe(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:18443", "listen address (loopback)")
	dir := fs.String("dir", "", "folder to serve")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := loopbackOnly(*addr); err != nil {
		return err
	}
	if *dir == "" {
		return errors.New("-dir is required")
	}
	fmt.Fprintf(stderr, "fakes serve: %s on http://%s\n", *dir, *addr)
	srv := &http.Server{Addr: *addr, Handler: ReleaseHandler(*dir), ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}

// ---- fake OpenRouter -------------------------------------------------------

// RehearsalVertical is the IAB category the fake model answers with; the
// rehearsal checks that it reaches the results CSV.
const RehearsalVertical = "Technology & Computing"

// Model is a fake OpenRouter: research requests (no tools) get a paragraph
// of text, classification requests get a tool call for the forced function
// with an argument for every property its schema lists.
type Model struct {
	research, classify atomic.Int64
}

// ModelStats is what GET /rehearsal/stats reports.
type ModelStats struct {
	Research int64 `json:"research"`
	Classify int64 `json:"classify"`
}

func (m *Model) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/chat/completions":
		m.chat(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/models":
		writeJSON(w, map[string]any{"data": []any{}})
	case r.Method == http.MethodGet && r.URL.Path == "/rehearsal/stats":
		writeJSON(w, ModelStats{Research: m.research.Load(), Classify: m.classify.Load()})
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

type chatRequest struct {
	Model string `json:"model"`
	Tools []struct {
		Function struct {
			Name       string `json:"name"`
			Parameters struct {
				Properties map[string]struct {
					Type string `json:"type"`
					Enum []any  `json:"enum"`
				} `json:"properties"`
			} `json:"parameters"`
		} `json:"function"`
	} `json:"tools"`
}

func (m *Model) chat(w http.ResponseWriter, r *http.Request) {
	var req chatRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
		http.Error(w, `{"error":{"message":"bad request"}}`, http.StatusBadRequest)
		return
	}
	usage := map[string]any{"prompt_tokens": 100, "completion_tokens": 50, "total_tokens": 150, "cost": 0.0001}
	message := map[string]any{"role": "assistant"}
	if len(req.Tools) == 0 {
		m.research.Add(1)
		message["content"] = "Rehearsal research from the fake model: this site is a long-running reference " +
			"resource about technology and computing with an established editorial team, a broad general " +
			"audience and no political content."
	} else {
		m.classify.Add(1)
		fn := req.Tools[0].Function
		args := map[string]any{}
		for name, p := range fn.Parameters.Properties {
			switch {
			case name == "vertical":
				args[name] = RehearsalVertical
			case len(p.Enum) > 0:
				args[name] = p.Enum[0]
			case p.Type == "array":
				args[name] = []any{}
			case p.Type == "boolean":
				args[name] = false
			case p.Type == "number" || p.Type == "integer":
				args[name] = 0
			default:
				args[name] = "Rehearsal " + name + " from the fake model."
			}
		}
		encoded, _ := json.Marshal(args)
		message["content"] = nil
		message["tool_calls"] = []any{map[string]any{
			"id": "call_rehearsal", "type": "function",
			"function": map[string]any{"name": fn.Name, "arguments": string(encoded)},
		}}
	}
	writeJSON(w, map[string]any{
		"id": "gen-rehearsal", "object": "chat.completion", "model": req.Model,
		"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": message}},
		"usage":   usage,
	})
}

// selfSignedTLS makes a CA and a leaf certificate for host signed by it, and
// returns the leaf and the CA's PEM.
func selfSignedTLS(host string) (tls.Certificate, []byte, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Lens rehearsal fake model CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	cert := tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
	return cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), nil
}

func cmdModel(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("model", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:443", "listen address (loopback)")
	host := fs.String("host", "openrouter.ai", "host name the certificate is for")
	caOut := fs.String("ca-out", "", "file to write the CA certificate to (PEM)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := loopbackOnly(*addr); err != nil {
		return err
	}
	if *caOut == "" {
		return errors.New("-ca-out is required")
	}
	cert, caPEM, err := selfSignedTLS(*host)
	if err != nil {
		return err
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", *addr)
	if err != nil {
		return err
	}
	// The CA is written once the port is open: the box waits for the file.
	if err := os.WriteFile(*caOut, caPEM, 0o644); err != nil { //nolint:gosec // G306: a CA certificate is public
		return err
	}
	fmt.Fprintf(stderr, "fakes model: https://%s on %s\n", *host, *addr)
	srv := &http.Server{
		Handler:           &Model{},
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
	}
	return srv.ServeTLS(ln, "", "")
}
