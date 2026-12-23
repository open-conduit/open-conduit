package web

import (
	"fmt"
	"net"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxBrandText is the longest a deployment name or portal label may be:
// enough for a name, short enough to sit in the header.
const maxBrandText = 40

// checkBranding checks the deployment name, portal link and bar script a
// view is given (Options.Name, PortalURL, PortalLabel, BarScript),
// defaulting the label. The
// template escapes them; this keeps them to one short line of text and
// the link to https:// or the view's own origin.
func checkBranding(o *Options) error {
	o.BarScript = strings.TrimSpace(o.BarScript)
	if err := checkBarScript(o.BarScript); err != nil {
		return err
	}
	o.Name, o.PortalURL, o.PortalLabel = strings.TrimSpace(o.Name), strings.TrimSpace(o.PortalURL), strings.TrimSpace(o.PortalLabel)
	if err := checkBrandText("name", o.Name); err != nil {
		return err
	}
	if err := checkBrandText("portal label", o.PortalLabel); err != nil {
		return err
	}
	if o.PortalURL == "" {
		if o.PortalLabel != "" {
			return fmt.Errorf("portal label %q needs a portal URL to link to", o.PortalLabel)
		}
		return nil
	}
	if err := checkPortalURL(o.PortalURL); err != nil {
		return err
	}
	if o.PortalLabel == "" {
		o.PortalLabel = "Portal"
	}
	return nil
}

func checkBrandText(what, v string) error {
	if utf8.RuneCountInString(v) > maxBrandText {
		return fmt.Errorf("%s %q is longer than %d characters", what, v, maxBrandText)
	}
	if strings.IndexFunc(v, func(r rune) bool { return unicode.IsControl(r) || r == utf8.RuneError }) >= 0 {
		return fmt.Errorf("%s %q must be one line of text", what, v)
	}
	return nil
}

// checkPortalURL accepts an absolute https:// URL with a host, or a path
// on the view's own origin ("/portal").
func checkPortalURL(v string) error {
	if onOwnOrigin(v) {
		return nil
	}
	if u, ok := cleanURL(v); ok && u.Scheme == "https" && u.Host != "" && u.User == nil {
		return nil
	}
	return fmt.Errorf("portal URL %q must be an https:// URL or a path starting with /", v)
}

// onOwnOrigin accepts a path on the view's own origin, never a URL that
// names another host without a scheme ("//host", "/\host").
func onOwnOrigin(v string) bool {
	u, ok := cleanURL(v)
	return ok && u.Scheme == "" && u.Host == "" && strings.HasPrefix(v, "/") && !strings.HasPrefix(v, "//")
}

// cleanURL parses v, refusing what a browser would read differently.
func cleanURL(v string) (*url.URL, bool) {
	if strings.IndexFunc(v, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) || r == '\\' }) >= 0 {
		return nil, false
	}
	u, err := url.Parse(v)
	return u, err == nil
}

// checkThemeDomain checks the domain the theme cookie is shared over
// (Options.ThemeDomain): the view's own host or a domain above it, since a
// browser refuses a cookie for any other. A bare top-level name or an IP
// address can't be shared over either.
func checkThemeDomain(o *Options) error {
	d := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(o.ThemeDomain), "."))
	if d == "" && o.ThemeDomain == "" {
		return nil
	}
	if strings.IndexFunc(d, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '.'
	}) >= 0 || !strings.Contains(d, ".") || net.ParseIP(d) != nil {
		return fmt.Errorf("theme domain %q must be a domain name, such as example.com", o.ThemeDomain)
	}
	if h := strings.ToLower(o.Host); net.ParseIP(h) != nil || h != d && !strings.HasSuffix(h, "."+d) {
		return fmt.Errorf("theme domain %q must be the view's host %q or a domain above it", o.ThemeDomain, o.Host)
	}
	o.ThemeDomain = d
	return nil
}
