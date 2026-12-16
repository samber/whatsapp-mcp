// Package brand holds the website's design files that the authorization
// pages reuse, so the consent page reads as part of the site: its design
// tokens, its logo and its text font. Tests keep each a byte-identical copy
// of the file under site/.
package brand

import (
	_ "embed"
	"slices"
	"strings"

	"github.com/samber/whatsapp-mcp/internal/mcpauth"
)

// ProductName is the product's name as the website writes it.
const ProductName = "WhatsApp MCP"

const (
	// privacyPath and termsPath are the website's legal pages (site/src/pages).
	privacyPath = "/privacy"
	termsPath   = "/terms"
)

var (
	// tokensCSS is site/src/styles/tokens.css: colours (light and dark),
	// type scale, spacing and radii.
	//go:embed tokens.css
	tokensCSS []byte

	// logoSVG is site/public/favicon.svg, the site's logo.
	//go:embed favicon.svg
	logoSVG []byte

	// fontWOFF2 is Schibsted Grotesk, the site's text font (latin subset,
	// variable weight), under the SIL Open Font License in OFL.txt.
	//go:embed schibsted-grotesk-latin-wght-normal.woff2
	fontWOFF2 []byte
)

// Branding returns the product's identity for the authorization pages.
// siteURL is the website's origin (--site-url); when empty, the pages link
// to no website, privacy policy or terms.
func Branding(siteURL string) mcpauth.Branding {
	b := mcpauth.Branding{
		ProductName: ProductName,
		TokensCSS:   slices.Clone(tokensCSS),
		FontWOFF2:   slices.Clone(fontWOFF2),
		LogoSVG:     slices.Clone(logoSVG),
	}

	if site := strings.TrimRight(siteURL, "/"); site != "" {
		b.SiteURL, b.PrivacyURL, b.TermsURL = site, site+privacyPath, site+termsPath
	}

	return b
}
