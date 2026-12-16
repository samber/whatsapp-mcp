package config

import (
	"strings"
	"testing"
)

func TestLoad_TrustedProxyHeaderDefaultOff(t *testing.T) {
	t.Parallel()

	cfg, err := Load(CmdServe, withArgs(), envFunc(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.TrustedProxyHeader != "" {
		t.Errorf("TrustedProxyHeader = %q, want empty (off)", cfg.TrustedProxyHeader)
	}
}

func TestLoad_TrustedProxyHeaderValues(t *testing.T) {
	t.Parallel()

	valid := []struct{ in, want string }{
		{"X-Forwarded-For", "X-Forwarded-For"},
		{"x-forwarded-for", "X-Forwarded-For"},
		{"Fly-Client-IP", "Fly-Client-Ip"},
		{" X-Real-IP ", "X-Real-Ip"},
	}

	for _, v := range valid {
		in, want := v.in, v.want

		cfg, err := Load(CmdServe, withArgs(), envFunc(map[string]string{"TRUSTED_PROXY_HEADER": in}))
		if err != nil {
			t.Errorf("%q: Load: %v", in, err)
			continue
		}

		if cfg.TrustedProxyHeader != want {
			t.Errorf("%q: TrustedProxyHeader = %q, want %q", in, cfg.TrustedProxyHeader, want)
		}
	}

	for _, in := range []string{"X Forwarded", "X-Forwarded-For:", "Bad\x00Name", "é-Header", strings.Repeat("a", maxProxyHeaderLen+1)} {
		_, err := Load(CmdServe, withArgs("--trusted-proxy-header="+in), envFunc(nil))
		if err == nil || !strings.Contains(err.Error(), "TRUSTED_PROXY_HEADER") || !strings.Contains(err.Error(), "X-Forwarded-For") {
			t.Errorf("%q: err = %v, want a refusal naming TRUSTED_PROXY_HEADER with an example", in, err)
		}
	}

	if _, err := Load(CmdServe, withArgs("--trusted-proxy-header="+strings.Repeat("a", maxProxyHeaderLen)), envFunc(nil)); err != nil {
		t.Errorf("header of exactly %d bytes refused: %v", maxProxyHeaderLen, err)
	}
}

func TestConfigPrinting_ShowsTrustedProxyHeader(t *testing.T) {
	t.Parallel()

	cfg, err := Load(CmdServe, withArgs("--trusted-proxy-header=X-Forwarded-For"), envFunc(nil))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(cfg.String(), "trusted_proxy_header=X-Forwarded-For") {
		t.Errorf("String() = %s, want the header name", cfg.String())
	}
}
