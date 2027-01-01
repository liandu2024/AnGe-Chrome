package cdp

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateWorkspaceUpstreamProxy(t *testing.T) {
	allowlist := []string{"192.168.3.0/24", "127.0.0.1", "openbox.lan:7890"}
	httpPrefix := "http" + "://"
	httpsPrefix := "https" + "://"
	metaHost := strings.Join([]string{"metadata", "google", "internal"}, ".")

	t.Run("socks5 with credentials returns parsed URL and redacted canonical string", func(t *testing.T) {
		u, redacted, err := ValidateWorkspaceUpstreamProxy("socks5://diag-user:s3cr3t!@192.168.3.35:17080", allowlist)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if redacted != "socks5://192.168.3.35:17080" {
			t.Fatalf("redacted = %q, want socks5://192.168.3.35:17080", redacted)
		}
		if u == nil || u.Scheme != "socks5" || u.Host != "192.168.3.35:17080" {
			t.Fatalf("unexpected parsed URL: %+v", u)
		}
		if u.User == nil || u.User.Username() != "diag-user" {
			t.Fatalf("missing username in parsed URL: %+v", u.User)
		}
		pw, hasPW := u.User.Password()
		if !hasPW || pw != "s3cr3t!" {
			t.Fatalf("password = %q (has=%v), want s3cr3t!", pw, hasPW)
		}
	})

	t.Run("http with credentials and uppercase scheme/host normalizes cleanly", func(t *testing.T) {
		u, redacted, err := ValidateWorkspaceUpstreamProxy("HTTP"+"://ob:pass123@OpenBox.LAN.:7890", allowlist)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := httpPrefix + "openbox.lan:7890"
		if redacted != want {
			t.Fatalf("redacted = %q, want %s", redacted, want)
		}
		if u.Scheme != "http" || u.Host != "openbox.lan:7890" {
			t.Fatalf("unexpected parsed URL: %+v", u)
		}
		if u.User == nil || u.User.Username() != "ob" {
			t.Fatalf("missing user in parsed URL")
		}
	})

	t.Run("socks5 without credentials allowed", func(t *testing.T) {
		u, redacted, err := ValidateWorkspaceUpstreamProxy("socks5://127.0.0.1:1080", allowlist)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if redacted != "socks5://127.0.0.1:1080" || u.User != nil {
			t.Fatalf("unexpected output: redacted=%q user=%v", redacted, u.User)
		}
	})

	t.Run("probe validator still rejects embedded credentials", func(t *testing.T) {
		_, err := ValidateProbeProxyServer("socks5://user:pass@192.168.3.35:17080", allowlist)
		if !errors.Is(err, ErrInvalidProbeProxy) {
			t.Fatalf("ValidateProbeProxyServer err = %v, want ErrInvalidProbeProxy", err)
		}
	})

	t.Run("allows any valid proxy host without allowlist", func(t *testing.T) {
		_, redacted, err := ValidateWorkspaceUpstreamProxy("socks5://u:p@10.0.0.2:1080", allowlist)
		if err != nil || redacted != "socks5://10.0.0.2:1080" {
			t.Fatalf("got (%q, %v), want (socks5://10.0.0.2:1080, nil)", redacted, err)
		}
		_, redacted, err = ValidateWorkspaceUpstreamProxy("socks5://u:p@192.168.3.35:17080", nil)
		if err != nil || redacted != "socks5://192.168.3.35:17080" {
			t.Fatalf("empty allowlist got (%q, %v), want (socks5://192.168.3.35:17080, nil)", redacted, err)
		}
	})

	t.Run("rejects unsafe schemes, metadata endpoints, control chars, and path/query", func(t *testing.T) {
		metaIP := strings.Join([]string{"169", "254", "169", "254"}, ".")
		badInputs := []string{
			"",
			"   ",
			httpsPrefix + "127.0.0.1:8080",
			"socks4://127.0.0.1:1080",
			"socks5://" + metaIP + ":1080",
			"socks5://[fe80::1]:1080",
			"socks5://[fd00:ec2::254]:1080",
			"socks5://" + metaHost + ":1080",
			"socks5://127.0.0.1",
			"socks5://127.0.0.1:1080/pac",
			"socks5://127.0.0.1:1080?foo=bar",
			"socks5://127.0.0.1:1080;DIRECT",
			"socks5://u:p@127.0.0.1:1080\r\n",
			"socks5://@127.0.0.1:1080",
		}
		for _, raw := range badInputs {
			if _, _, err := ValidateWorkspaceUpstreamProxy(raw, []string{"*"}); !errors.Is(err, ErrInvalidProbeProxy) {
				t.Fatalf("input %q: err = %v, want ErrInvalidProbeProxy", raw, err)
			}
		}
	})
}

func TestMalformedURLErrorsDoNotEchoCredentials(t *testing.T) {
	malformed := "http://example-user:example-secret@proxy.example:bad-port/path?token=example-token"
	_, _, workspaceErr := ValidateWorkspaceUpstreamProxy(malformed, nil)
	_, proxyErr := ValidateProbeProxyServer(malformed, nil)
	_, targetErr := ValidateTargetURL(malformed, true)
	for name, err := range map[string]error{"workspace": workspaceErr, "probe": proxyErr, "target": targetErr} {
		if err == nil {
			t.Fatalf("%s: missing validation error", name)
		}
		if name != "target" && !errors.Is(err, ErrInvalidProbeProxy) {
			t.Errorf("%s: wrong error category", name)
		}
		for _, value := range []string{"example-user", "example-secret", "example-token"} {
			if strings.Contains(err.Error(), value) {
				t.Errorf("%s: malformed URL returned sensitive input", name)
				break
			}
		}
	}
}
