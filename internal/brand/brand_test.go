package brand

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"testing"
)

const (
	// siteDesignPath is the website's design tokens, relative to this package.
	siteDesignPath = "../../site/src/styles/tokens.css"
	// siteFaviconPath is the website's logo, relative to this package.
	siteFaviconPath = "../../site/public/favicon.svg"
	// siteFontPath is the font the website bundles; it exists only after
	// `npm ci` in site/, since node_modules is not committed.
	siteFontPath = "../../site/node_modules/@fontsource-variable/schibsted-grotesk/files/schibsted-grotesk-latin-wght-normal.woff2"
	// woff2Magic opens every WOFF2 file.
	woff2Magic = "wOF2"
	// testSiteURL is a website origin for the link tests.
	testSiteURL = "https://site.example"
)

// wantSameBytes fails when got differs from the file at path.
func wantSameBytes(t *testing.T, got []byte, path string) {
	t.Helper()

	want, err := os.ReadFile(path) //nolint:gosec // G304: path is one of this file's constants
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	if !bytes.Equal(got, want) {
		t.Errorf("embedded copy differs from %s: copy the site file into internal/brand", path)
	}
}

// TestBrand_TokensMatchSite keeps the pages' colours, type scale and spacing
// a byte-for-byte copy of the website's, so a site redesign cannot leave the
// consent page behind.
func TestBrand_TokensMatchSite(t *testing.T) {
	t.Parallel()

	wantSameBytes(t, Branding("").TokensCSS, siteDesignPath)
}

// TestBrand_LogoMatchesSiteFavicon keeps the pages' logo a copy of the website's.
func TestBrand_LogoMatchesSiteFavicon(t *testing.T) {
	t.Parallel()

	wantSameBytes(t, Branding("").LogoSVG, siteFaviconPath)
}

// TestBrand_FontMatchesSitePackage compares the embedded font with the one
// the website bundles, when site/ dependencies are installed.
func TestBrand_FontMatchesSitePackage(t *testing.T) {
	t.Parallel()

	font := Branding("").FontWOFF2
	if !bytes.HasPrefix(font, []byte(woff2Magic)) {
		t.Fatalf("embedded font does not start with %q", woff2Magic)
	}

	if _, err := os.Stat(siteFontPath); errors.Is(err, fs.ErrNotExist) {
		t.Skipf("%s not installed: run npm ci in site/", siteFontPath)
	}

	wantSameBytes(t, font, siteFontPath)
}

func TestBrand_Links(t *testing.T) {
	t.Parallel()

	b := Branding(testSiteURL)
	if b.ProductName != ProductName || b.SiteURL != testSiteURL ||
		b.PrivacyURL != testSiteURL+"/privacy" || b.TermsURL != testSiteURL+"/terms" {
		t.Errorf("Branding(%q) = %q, %q, %q, %q; want the product name and the site's pages",
			testSiteURL, b.ProductName, b.SiteURL, b.PrivacyURL, b.TermsURL)
	}

	if b := Branding(testSiteURL + "/"); b.PrivacyURL != testSiteURL+"/privacy" {
		t.Errorf("Branding with a trailing slash: privacy URL = %q, want %q", b.PrivacyURL, testSiteURL+"/privacy")
	}

	if b := Branding(""); b.SiteURL != "" || b.PrivacyURL != "" || b.TermsURL != "" {
		t.Errorf("Branding(\"\") links = %q, %q, %q; want none without a website", b.SiteURL, b.PrivacyURL, b.TermsURL)
	}
}
