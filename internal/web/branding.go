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

// checkBranding checks the deployment name and portal link a view is
// given (Options.Name, PortalURL, PortalLabel), defaulting the label. The
// template escapes them; this keeps them to one short line of text and
// the link to https:// or the view's own origin.
func checkBranding(o *Options) error {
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
// on the view's own origin ("/portal"), never one that names another
// host without a scheme ("//host", "/\host").
func checkPortalURL(v string) error {
	bad := fmt.Errorf("portal URL %q must be an https:// URL or a path starting with /", v)
	if strings.IndexFunc(v, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) || r == '\\' }) >= 0 {
		return bad
	}
	u, err := url.Parse(v)
	if err != nil {
		return bad
	}
	switch {
	case u.Scheme == "https" && u.Host != "" && u.User == nil:
		return nil
	case u.Scheme == "" && u.Host == "" && strings.HasPrefix(v, "/") && !strings.HasPrefix(v, "//"):
		return nil
	}
	return bad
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
