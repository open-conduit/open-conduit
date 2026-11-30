package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Ambient resolves the daemon's own AWS identity when a connection has no
// key pair, through the AWS SDKs' default credential chain, in its order:
//
//  1. AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY (with AWS_SESSION_TOKEN)
//     in the environment;
//  2. web identity: AWS_WEB_IDENTITY_TOKEN_FILE and AWS_ROLE_ARN (EKS IRSA),
//     exchanged with sts:AssumeRoleWithWebIdentity;
//  3. the shared config and credentials files (an SSO or named profile, a
//     credential_process), read through the AWS CLI's `aws configure
//     export-credentials` when the files or AWS_PROFILE exist;
//  4. the container credentials endpoint:
//     AWS_CONTAINER_CREDENTIALS_RELATIVE_URI or _FULL_URI, with
//     AWS_CONTAINER_AUTHORIZATION_TOKEN[_FILE] (ECS, Fargate, EKS Pod
//     Identity);
//  5. the EC2 instance metadata service, IMDSv2 only.
//
// A source that is configured and fails ends the chain with its error
// rather than falling through to the next, as the SDKs do, so the
// identity is never a surprise one. Profile, when set, skips the chain for
// the AWS CLI's export of that profile. Credentials that expire are kept
// until five minutes before they do; none are ever logged, and errors name
// the source and what went wrong, never a credential.
type Ambient struct {
	// Profile is the AWS CLI profile to export, "" for the default chain.
	Profile string
	// Getenv and Export replace the environment and the AWS CLI (tests).
	Getenv func(string) string
	Export func(ctx context.Context, profile string) ([]byte, error)
	Now    func() time.Time
	// HTTP replaces the client STS is called with for web identity
	// (tests).
	HTTP *http.Client
	// ContainerHost replaces 169.254.170.2, the host a relative container
	// credentials URI is on (tests).
	ContainerHost string
	// LookupHost replaces the resolver a container endpoint's host name
	// is checked with (tests).
	LookupHost func(ctx context.Context, host string) ([]string, error)

	mu      sync.Mutex
	cached  Keys
	expires time.Time
}

// refreshBefore is how long before they expire cached credentials are
// replaced.
const refreshBefore = 5 * time.Minute

// Keys resolves the ambient identity.
func (a *Ambient) Keys(ctx context.Context) (Keys, error) {
	if id, secret := a.getenv("AWS_ACCESS_KEY_ID"), a.getenv("AWS_SECRET_ACCESS_KEY"); id != "" && secret != "" && a.Profile == "" {
		return Keys{AccessKeyID: id, SecretAccessKey: secret, SessionToken: a.getenv("AWS_SESSION_TOKEN")}, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cached.AccessKeyID != "" && (a.expires.IsZero() || a.now().Before(a.expires.Add(-refreshBefore))) {
		return a.cached, nil
	}
	keys, expires, err := a.resolve(ctx)
	if err != nil {
		return Keys{}, err
	}
	a.cached, a.expires = keys, expires
	return keys, nil
}

func (a *Ambient) resolve(ctx context.Context) (Keys, time.Time, error) {
	if a.Profile != "" {
		return a.exportProfile(ctx, a.Profile)
	}
	// Web identity is set up by its token file, as in the SDKs: a bare
	// AWS_ROLE_ARN, which other tools read, doesn't stop the chain.
	if file := a.getenv("AWS_WEB_IDENTITY_TOKEN_FILE"); file != "" {
		return a.webIdentity(ctx, file, a.getenv("AWS_ROLE_ARN"))
	}
	if a.sharedConfig() {
		keys, expires, err := a.exportProfile(ctx, "")
		// A profile named in AWS_PROFILE must answer; the default
		// profile may be empty, and the CLI absent, so the chain goes
		// on.
		if err == nil || a.getenv("AWS_PROFILE") != "" {
			return keys, expires, err
		}
	}
	if a.getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI") != "" || a.getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI") != "" {
		return a.container(ctx)
	}
	if !strings.EqualFold(a.getenv("AWS_EC2_METADATA_DISABLED"), "true") {
		return a.instance(ctx)
	}
	return Keys{}, time.Time{}, fmt.Errorf("%w: no credentials in the environment, web identity, shared config or container endpoint, and instance metadata is disabled", ErrNoBaseIdentity)
}

func (a *Ambient) getenv(k string) string {
	if a.Getenv != nil {
		return a.Getenv(k)
	}
	return os.Getenv(k)
}

func (a *Ambient) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func noIdentity(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrNoBaseIdentity}, args...)...)
}

// sharedConfig is whether the shared config or credentials file, or a
// profile named in AWS_PROFILE, could give credentials.
func (a *Ambient) sharedConfig() bool {
	if a.getenv("AWS_PROFILE") != "" {
		return true
	}
	home := a.getenv("HOME")
	if home == "" && a.Getenv == nil {
		home, _ = os.UserHomeDir()
	}
	for _, f := range []struct{ env, name string }{{"AWS_CONFIG_FILE", "config"}, {"AWS_SHARED_CREDENTIALS_FILE", "credentials"}} {
		path := a.getenv(f.env)
		if path == "" && home != "" {
			path = filepath.Join(home, ".aws", f.name)
		}
		if path == "" {
			continue
		}
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// exportProfile is what the AWS CLI exports for profile ("" for its
// default).
func (a *Ambient) exportProfile(ctx context.Context, profile string) (Keys, time.Time, error) {
	export := a.Export
	if export == nil {
		export = exportCLI
	}
	raw, err := export(ctx, profile)
	if err != nil {
		return Keys{}, time.Time{}, noIdentity("the AWS CLI exported no credentials for the shared config: %s", safeExportError(err))
	}
	var p Process
	if json.Unmarshal(raw, &p) != nil || p.AccessKeyID == "" || p.SecretAccessKey == "" {
		return Keys{}, time.Time{}, noIdentity("the AWS CLI's export was not credential_process JSON")
	}
	var expires time.Time
	if p.Expiration != "" {
		if t, err := time.Parse(time.RFC3339, p.Expiration); err == nil {
			expires = t
		}
	}
	return Keys{AccessKeyID: p.AccessKeyID, SecretAccessKey: p.SecretAccessKey, SessionToken: p.SessionToken}, expires, nil
}

// safeExportError names how the export failed, never what the CLI printed.
func safeExportError(err error) string {
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		return "it exited with status " + strconv.Itoa(exit.ExitCode())
	case errors.Is(err, errNoCLI):
		return "the AWS CLI is not installed"
	case errors.Is(err, context.DeadlineExceeded):
		return "it timed out"
	}
	return "it failed"
}

var errNoCLI = errors.New("no aws CLI")

func exportCLI(ctx context.Context, profile string) ([]byte, error) {
	path, err := exec.LookPath("aws")
	if err != nil {
		return nil, errNoCLI
	}
	args := []string{"configure", "export-credentials", "--format", "process"}
	if profile != "" {
		args = append(args, "--profile", profile)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, path, args...).Output()
}

// webIdentity exchanges the token in file for credentials for role with
// sts:AssumeRoleWithWebIdentity, a call that is not signed. The file is
// read each time, since the platform rotates it.
func (a *Ambient) webIdentity(ctx context.Context, file, role string) (Keys, time.Time, error) {
	if file == "" || role == "" {
		return Keys{}, time.Time{}, noIdentity("web identity needs both AWS_WEB_IDENTITY_TOKEN_FILE and AWS_ROLE_ARN")
	}
	token, err := readSmall(file)
	if err != nil || token == "" {
		return Keys{}, time.Time{}, noIdentity("the web identity token file can't be read")
	}
	session := a.getenv("AWS_ROLE_SESSION_NAME")
	if session == "" {
		session = "open-conduit-" + strconv.FormatInt(a.now().UnixNano(), 10)
	}
	region := a.getenv("AWS_REGION")
	if region == "" {
		region = a.getenv("AWS_DEFAULT_REGION")
	}
	endpoint := a.getenv("AWS_ENDPOINT_URL_STS")
	if endpoint == "" {
		endpoint = a.getenv("AWS_ENDPOINT_URL")
	}
	if endpoint == "" && region == "" {
		endpoint = "https://sts.amazonaws.com"
	}
	sts := &STS{Region: region, Endpoint: endpoint, HTTP: a.HTTP, Now: a.Now}
	c, err := sts.AssumeRoleWithWebIdentity(ctx, role, session, token)
	var se *STSError
	switch {
	case errors.As(err, &se):
		return Keys{}, time.Time{}, noIdentity("STS refused the web identity: %s", se.Error())
	case err != nil:
		return Keys{}, time.Time{}, noIdentity("STS could not be reached for the web identity")
	}
	return c.Keys, c.Expiration, nil
}

// readSmall is a small file's content, trimmed of surrounding space.
func readSmall(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 64<<10))
	return strings.TrimSpace(string(data)), err
}

// containerHost is where a relative container credentials URI is served:
// the ECS agent's address.
const containerHost = "169.254.170.2"

// containerAddrs are the addresses AWS documents for a container
// credentials endpoint served over plain HTTP: the ECS agent and EKS Pod
// Identity's agent, in IPv4 and IPv6. Loopback is allowed besides.
var containerAddrs = []netip.Addr{
	netip.MustParseAddr("169.254.170.2"),
	netip.MustParseAddr("169.254.170.23"),
	netip.MustParseAddr("fd00:ec2::23"),
}

func allowedContainerAddr(a netip.Addr) bool {
	a = a.Unmap()
	if a.IsLoopback() {
		return true
	}
	for _, c := range containerAddrs {
		if a == c {
			return true
		}
	}
	return false
}

// container reads credentials from the container credentials endpoint. A
// full URI over HTTP is trusted only when every address its host has is
// one AWS documents, checked as the connection is made, so a name that
// resolves elsewhere later can't be used; over HTTPS any host is.
func (a *Ambient) container(ctx context.Context) (Keys, time.Time, error) {
	var u *url.URL
	if rel := a.getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"); rel != "" {
		host := a.ContainerHost
		if host == "" {
			host = containerHost
		}
		if !strings.HasPrefix(rel, "/") {
			return Keys{}, time.Time{}, noIdentity("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI is not a path")
		}
		parsed, err := url.Parse("http://" + host + rel)
		if err != nil {
			return Keys{}, time.Time{}, noIdentity("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI is not a path")
		}
		u = parsed
	} else {
		parsed, err := url.Parse(a.getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI"))
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
			return Keys{}, time.Time{}, noIdentity("AWS_CONTAINER_CREDENTIALS_FULL_URI is not an http or https URL")
		}
		u = parsed
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{Proxy: nil, DialContext: dialer.DialContext, ForceAttemptHTTP2: true}
	if u.Scheme == "http" && a.getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI") == "" {
		lookup := a.LookupHost
		if lookup == nil {
			lookup = net.DefaultResolver.LookupHost
		}
		// Check the address the connection is made to, not one
		// looked up beforehand.
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := lookup(ctx, host)
			if err != nil || len(ips) == 0 {
				return nil, errContainerHost
			}
			for _, ip := range ips {
				parsed, err := netip.ParseAddr(ip)
				if err != nil || !allowedContainerAddr(parsed) {
					return nil, errContainerHost
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0], port))
		}
		if h := u.Hostname(); h != "" {
			if ip, err := netip.ParseAddr(h); err == nil && !allowedContainerAddr(ip) {
				return Keys{}, time.Time{}, noIdentity("the container credentials endpoint is plain HTTP at a host AWS doesn't document for it (only loopback, 169.254.170.2, 169.254.170.23 or fd00:ec2::23, or any host over HTTPS)")
			}
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Keys{}, time.Time{}, noIdentity("the container credentials endpoint is not a URL")
	}
	auth := a.getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN")
	if file := a.getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"); file != "" {
		if auth, err = readSmall(file); err != nil {
			return Keys{}, time.Time{}, noIdentity("the container authorization token file can't be read")
		}
	}
	if strings.ContainsAny(auth, "\r\n") {
		return Keys{}, time.Time{}, noIdentity("the container authorization token has a line break")
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer transport.CloseIdleConnections()
	resp, err := client.Do(req)
	if errors.Is(err, errContainerHost) {
		return Keys{}, time.Time{}, noIdentity("the container credentials endpoint is plain HTTP at a host AWS doesn't document for it (only loopback, 169.254.170.2, 169.254.170.23 or fd00:ec2::23, or any host over HTTPS)")
	}
	if err != nil {
		return Keys{}, time.Time{}, noIdentity("the container credentials endpoint could not be reached")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Keys{}, time.Time{}, noIdentity("the container credentials endpoint answered HTTP %d", resp.StatusCode)
	}
	return decodeServed(resp.Body, "the container credentials endpoint")
}

var errContainerHost = errors.New("container credentials host not allowed")

// served is the JSON the container endpoint and instance metadata answer
// with.
type served struct {
	Code            string `json:"Code"`
	AccessKeyID     string `json:"AccessKeyId"`
	SecretAccessKey string `json:"SecretAccessKey"`
	Token           string `json:"Token"`
	Expiration      string `json:"Expiration"`
}

func decodeServed(body io.Reader, source string) (Keys, time.Time, error) {
	var s served
	if json.NewDecoder(io.LimitReader(body, 64<<10)).Decode(&s) != nil || s.AccessKeyID == "" || s.SecretAccessKey == "" {
		return Keys{}, time.Time{}, noIdentity("%s answered without credentials", source)
	}
	if s.Code != "" && s.Code != "Success" {
		return Keys{}, time.Time{}, noIdentity("%s answered %s", source, s.Code)
	}
	var expires time.Time
	if s.Expiration != "" {
		t, err := time.Parse(time.RFC3339, s.Expiration)
		if err != nil {
			return Keys{}, time.Time{}, noIdentity("%s answered an expiry that isn't a time", source)
		}
		expires = t
	}
	return Keys{AccessKeyID: s.AccessKeyID, SecretAccessKey: s.SecretAccessKey, SessionToken: s.Token}, expires, nil
}

// instance reads the instance profile's credentials from the EC2 instance
// metadata service with IMDSv2: a session token from a PUT, then the role
// and its credentials. IMDSv1 is never used.
func (a *Ambient) instance(ctx context.Context) (Keys, time.Time, error) {
	endpoint := a.getenv("AWS_EC2_METADATA_SERVICE_ENDPOINT")
	if endpoint == "" {
		endpoint = "http://169.254.169.254"
		if strings.EqualFold(a.getenv("AWS_EC2_METADATA_SERVICE_ENDPOINT_MODE"), "IPv6") {
			endpoint = "http://[fd00:ec2::254]"
		}
	}
	endpoint = strings.TrimSuffix(endpoint, "/")
	// The service answers at once on EC2; elsewhere, nothing answers,
	// and a short dial keeps the chain from hanging.
	transport := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: time.Second}).DialContext}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(method, path string, header http.Header) (string, error) {
		req, err := http.NewRequestWithContext(ctx, method, endpoint+path, nil)
		if err != nil {
			return "", err
		}
		req.Header = header
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if err != nil {
			return "", err
		}
		if resp.StatusCode != http.StatusOK {
			return "", &imdsStatus{resp.StatusCode}
		}
		return string(body), nil
	}
	token, err := get(http.MethodPut, "/latest/api/token", http.Header{"X-Aws-Ec2-Metadata-Token-Ttl-Seconds": {"21600"}})
	if err != nil {
		return Keys{}, time.Time{}, noIdentity("instance metadata gave no IMDSv2 session (%s)", imdsReason(err))
	}
	header := http.Header{"X-Aws-Ec2-Metadata-Token": {token}}
	roles, err := get(http.MethodGet, "/latest/meta-data/iam/security-credentials/", header)
	if err != nil {
		return Keys{}, time.Time{}, noIdentity("instance metadata names no instance profile role (%s)", imdsReason(err))
	}
	role, _, _ := strings.Cut(strings.TrimSpace(roles), "\n")
	if role == "" || strings.ContainsAny(role, "/?#") {
		return Keys{}, time.Time{}, noIdentity("instance metadata names no instance profile role")
	}
	creds, err := get(http.MethodGet, "/latest/meta-data/iam/security-credentials/"+url.PathEscape(role), header)
	if err != nil {
		return Keys{}, time.Time{}, noIdentity("instance metadata gave no credentials for its role (%s)", imdsReason(err))
	}
	return decodeServed(strings.NewReader(creds), "instance metadata")
}

type imdsStatus struct{ code int }

func (e *imdsStatus) Error() string { return "HTTP " + strconv.Itoa(e.code) }

func imdsReason(err error) string {
	var s *imdsStatus
	if errors.As(err, &s) {
		return s.Error()
	}
	return "not reachable"
}

// Process is the JSON a credential_process prints, which the AWS CLI and
// every AWS SDK read.
type Process struct {
	Version         int    `json:"Version"`
	AccessKeyID     string `json:"AccessKeyId"`
	SecretAccessKey string `json:"SecretAccessKey"`
	SessionToken    string `json:"SessionToken,omitempty"`
	Expiration      string `json:"Expiration,omitempty"`
}
