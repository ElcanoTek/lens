// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ElcanoTek/lens/internal/openrouter"
)

func newKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyAcceptsOnlyTheTrustedSignerAndUnchangedBytes(t *testing.T) {
	pub, priv := newKey(t)
	otherPub, otherPriv := newKey(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "SHA256SUMS")
	writeFile(t, file, "abc  lens-linux-amd64\n")
	if err := SignFile(priv, DefaultIdentity, DefaultIssuer, file); err != nil {
		t.Fatal(err)
	}
	bundle := file + ".sigstore.json"
	if err := VerifyFile(pub, bundle, DefaultIdentity, DefaultIssuer, file); err != nil {
		t.Fatalf("a bundle by the trusted key was refused: %v", err)
	}

	cases := []struct {
		name, identity, issuer, want string
		setup                        func(t *testing.T) string // returns the file to verify
		key                          ed25519.PublicKey
	}{
		{name: "another signer's key", identity: DefaultIdentity, issuer: DefaultIssuer, key: otherPub,
			want: "does not verify", setup: func(*testing.T) string { return file }},
		{name: "another workflow identity", identity: "https://github.com/someone/lens/.github/workflows/release.yml@refs/heads/main",
			issuer: DefaultIssuer, key: pub, want: "identity", setup: func(*testing.T) string { return file }},
		{name: "another issuer", identity: DefaultIdentity, issuer: "https://issuer.invalid", key: pub,
			want: "issuer", setup: func(*testing.T) string { return file }},
		{name: "tampered file", identity: DefaultIdentity, issuer: DefaultIssuer, key: pub, want: "digest",
			setup: func(t *testing.T) string {
				tampered := filepath.Join(t.TempDir(), "SHA256SUMS")
				writeFile(t, tampered, "abd  lens-linux-amd64\n")
				return tampered
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := VerifyFile(tc.key, bundle, tc.identity, tc.issuer, tc.setup(t))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("VerifyFile = %v, want an error containing %q", err, tc.want)
			}
		})
	}

	t.Run("bundle re-signed by another key", func(t *testing.T) {
		if err := SignFile(otherPriv, DefaultIdentity, DefaultIssuer, file); err != nil {
			t.Fatal(err)
		}
		if err := VerifyFile(pub, bundle, DefaultIdentity, DefaultIssuer, file); err == nil {
			t.Fatal("a bundle signed by an untrusted key verified")
		}
	})
}

func TestVerifyBlobRefusesWithoutABuiltInKey(t *testing.T) {
	old := trustedKey
	t.Cleanup(func() { trustedKey = old })
	trustedKey = ""
	_, priv := newKey(t)
	file := filepath.Join(t.TempDir(), "f")
	writeFile(t, file, "x")
	if err := SignFile(priv, DefaultIdentity, DefaultIssuer, file); err != nil {
		t.Fatal(err)
	}
	args := []string{"verify-blob", "--bundle", file + ".sigstore.json", "--certificate-identity", DefaultIdentity,
		"--certificate-oidc-issuer", DefaultIssuer, file}
	if code := run(args, io.Discard, io.Discard); code == 0 {
		t.Fatal("verify-blob passed with no trusted key built in")
	}
	trustedKey = base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey))
	// cosign's --flag=value spelling, as install.sh passes none but release.sh may.
	args[1] = "--bundle=" + file + ".sigstore.json"
	args = append(args[:2], args[3:]...)
	if code := run(args, io.Discard, io.Discard); code != 0 {
		t.Fatalf("verify-blob refused a good bundle with the key built in: exit %d", code)
	}
}

func TestWriteReleaseMatchesWhatTheReleaseScriptsCheck(t *testing.T) {
	_, priv := newKey(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "lens")
	writeFile(t, bin, "binary bytes")
	for _, layout := range []int{2, 0} {
		rel := filepath.Join(dir, "rel", strings.Repeat("x", layout+1))
		spec := ReleaseSpec{Tag: "v2026.12.28.1", Commit: strings.Repeat("a", 40), Binary: bin, Layout: layout,
			Identity: DefaultIdentity, Issuer: DefaultIssuer}
		if err := WriteRelease(priv, rel, spec); err != nil {
			t.Fatal(err)
		}
		relJSON, err := os.ReadFile(filepath.Join(rel, "release.json"))
		if err != nil {
			t.Fatal(err)
		}
		hasLayout := strings.Contains(string(relJSON), `"layout": 2`)
		if hasLayout != (layout == 2) {
			t.Fatalf("layout %d: release.json = %s", layout, relJSON)
		}
		for _, want := range []string{`"tag": "v2026.12.28.1"`, `"commit": "` + strings.Repeat("a", 40) + `"`} {
			if !strings.Contains(string(relJSON), want) {
				t.Fatalf("release.json lacks %s: %s", want, relJSON)
			}
		}
		sums, err := os.ReadFile(filepath.Join(rel, "SHA256SUMS"))
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"lens-linux-amd64", "release.json"} {
			body, err := os.ReadFile(filepath.Join(rel, name))
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(body)
			if !strings.Contains(string(sums), hex.EncodeToString(sum[:])+"  "+name+"\n") {
				t.Fatalf("SHA256SUMS does not cover %s:\n%s", name, sums)
			}
		}
		for _, name := range []string{"SHA256SUMS", "lens-linux-amd64"} {
			if err := VerifyFile(priv.Public().(ed25519.PublicKey), filepath.Join(rel, name+".sigstore.json"),
				DefaultIdentity, DefaultIssuer, filepath.Join(rel, name)); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
	}
}

func TestReleaseHandlerServesFilesOnlyByGet(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "latest.json"), `{"tag_name": "v2026.12.28.1"}`)
	srv := httptest.NewServer(ReleaseHandler(dir))
	defer srv.Close()
	get := func(method, path string) int {
		req, err := http.NewRequestWithContext(context.Background(), method, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := get(http.MethodGet, "/latest.json"); got != http.StatusOK {
		t.Fatalf("GET latest.json = %d", got)
	}
	if got := get(http.MethodPost, "/latest.json"); got != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d, want 405", got)
	}
	if got := get(http.MethodGet, "/"); got != http.StatusNotFound {
		t.Fatalf("directory listing = %d, want 404", got)
	}
}

func TestLoopbackOnly(t *testing.T) {
	for addr, ok := range map[string]bool{"127.0.0.1:443": true, "[::1]:80": true, "0.0.0.0:443": false, ":443": false, "10.0.0.1:1": false} {
		if err := loopbackOnly(addr); (err == nil) != ok {
			t.Errorf("loopbackOnly(%q) = %v", addr, err)
		}
	}
}

// The fake model must answer in shapes Lens's real OpenRouter client accepts:
// the website research fallback a rehearsal job takes (the box has no network,
// so the direct scrape fails), then the classification of that research.
func TestModelAnswersParseWithTheRealOpenRouterClient(t *testing.T) {
	m := &Model{}
	srv := httptest.NewServer(m)
	defer srv.Close()
	c, err := openrouter.New(openrouter.Options{APIKey: "rehearsal-test-key", Model: "~openai/gpt-luna-latest",
		BaseURL: srv.URL + "/api/v1", MaxRetries: 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	research := c.ResearchWebsite(ctx, "example.com", openrouter.ResearchOptions{Model: "perplexity/sonar"})
	if !research.Success || research.Content == "" {
		t.Fatalf("research = %+v, want success with content", research)
	}
	got := c.ClassifySite(ctx, openrouter.SiteInput{Domain: "example.com", Content: research.Content, Source: openrouter.SourceResearch})
	if !got.Success {
		t.Fatalf("classification failed: %s", got.Error)
	}
	if got.VerticalTier1 != RehearsalVertical {
		t.Fatalf("vertical tier 1 = %q, want %q (the taxonomy must resolve the fake's answer)", got.VerticalTier1, RehearsalVertical)
	}
	if m.research.Load() != 1 || m.classify.Load() != 1 {
		t.Fatalf("stats research=%d classify=%d, want 1 and 1", m.research.Load(), m.classify.Load())
	}
}

func TestSelfSignedTLSCertifiesTheHost(t *testing.T) {
	cert, caPEM, err := selfSignedTLS("openrouter.ai")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(&Model{})
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	defer srv.Close()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("the CA PEM does not parse")
	}
	// openrouter.ai resolves to the test server, as /etc/hosts makes it in the box.
	addr := srv.Listener.Addr().String()
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://openrouter.ai/api/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("a client trusting only the fake CA could not reach https://openrouter.ai: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/models = %d", resp.StatusCode)
	}
}
