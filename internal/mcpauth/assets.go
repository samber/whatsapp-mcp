package mcpauth

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
)

const (
	// pathAssets holds the files the pages load. Every one is served by the
	// authorization server itself: the pages make no third-party request.
	pathAssets    = "/oauth/assets/"
	pathTokensCSS = pathAssets + "tokens.css"
	pathPagesCSS  = pathAssets + "pages.css"
	pathFont      = pathAssets + "font.woff2"
	pathLogo      = pathAssets + "logo.svg"

	// cacheControlImmutable lets browsers keep an asset for a year: pages
	// reference each one with a version taken from its content, so a
	// changed file gets a new URL.
	cacheControlImmutable = "public, max-age=31536000, immutable"
	// assetVersionBytes is how much of the SHA-256 of an asset names its
	// version: 48 bits tell one product's successive files apart.
	assetVersionBytes = 6
	// paramAssetVersion carries the version in an asset URL.
	paramAssetVersion = "v"

	mediaTypeCSS   = "text/css; charset=utf-8"
	mediaTypeWOFF2 = "font/woff2"
	mediaTypeSVG   = "image/svg+xml"

	// headerSVGCSP applies when the logo is opened as a document rather
	// than shown by an img element: no script, nothing loaded.
	headerSVGCSP = "default-src 'none'; style-src 'unsafe-inline'; sandbox"

	// fontFamily names Branding.FontWOFF2 in the stylesheet. The pages
	// list it before the product's own --font-text stack.
	fontFamily = "mcpauth text"
	// fontWeights is the weight axis of the variable fonts the products'
	// sites ship (400 to 900); the pages use 400 to 700.
	fontWeights = "400 900"
)

// pagesCSS styles the layout, the consent page and the error page from the
// product's design tokens.
//
//go:embed assets/pages.css
var pagesCSS []byte

// asset is one file the pages load.
type asset struct {
	path      string
	mediaType string
	body      []byte
	// version is a digest of body, sent as the v parameter of its URL.
	version string
	// csp, when set, is the asset's own Content-Security-Policy.
	csp string
}

func newAsset(path, mediaType string, body []byte) *asset {
	sum := sha256.Sum256(body)

	return &asset{path: path, mediaType: mediaType, body: body, version: hex.EncodeToString(sum[:assetVersionBytes])}
}

// href is the URL the pages reference a: its path and its version.
func (a *asset) href() string {
	if a == nil {
		return ""
	}

	return a.path + "?" + paramAssetVersion + "=" + a.version
}

// pageAssets are the files of the pages. tokens, font and logo are nil when
// the product's branding has none.
type pageAssets struct {
	styles, tokens, font, logo *asset
}

// newPageAssets builds the pages' files from b. The stylesheet declares the
// font only when the product ships one.
func newPageAssets(b Branding) pageAssets {
	var a pageAssets

	if len(b.TokensCSS) > 0 {
		a.tokens = newAsset(pathTokensCSS, mediaTypeCSS, b.TokensCSS)
	}

	if len(b.FontWOFF2) > 0 {
		a.font = newAsset(pathFont, mediaTypeWOFF2, b.FontWOFF2)
	}

	if len(b.LogoSVG) > 0 {
		a.logo = newAsset(pathLogo, mediaTypeSVG, b.LogoSVG)
		a.logo.csp = headerSVGCSP
	}

	var css bytes.Buffer
	if a.font != nil {
		fmt.Fprintf(&css, "@font-face{font-family:%q;font-style:normal;font-weight:%s;font-display:swap;src:url(%q) format(\"woff2\")}\n",
			fontFamily, fontWeights, a.font.href())
	}

	css.Write(pagesCSS)
	a.styles = newAsset(pathPagesCSS, mediaTypeCSS, css.Bytes())

	return a
}

// all returns the assets the product has.
func (a pageAssets) all() []*asset {
	var out []*asset

	for _, x := range []*asset{a.styles, a.tokens, a.font, a.logo} {
		if x != nil {
			out = append(out, x)
		}
	}

	return out
}

// serveAsset answers GET on an asset's path, whatever its version: pages
// always reference the current one.
func (s *Server) serveAsset(a *asset) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", a.mediaType)
		h.Set("Content-Length", strconv.Itoa(len(a.body)))
		h.Set("Cache-Control", cacheControlImmutable)
		h.Set("X-Content-Type-Options", "nosniff")

		if a.csp != "" {
			h.Set("Content-Security-Policy", a.csp)
		}

		if _, err := w.Write(a.body); err != nil {
			s.log.DebugContext(r.Context(), "mcpauth: write asset", slog.String("path", a.path), slog.Any("error", err))
		}
	}
}
