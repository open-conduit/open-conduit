package aws

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extensions/aws/sigv4"
)

// RDSToken is the subcommand that prints an RDS IAM database
// authentication token, for storage.json's password source:
//
//	open-conduit extension-run aws rds-token --host H --port P --user U [--region R]
const RDSToken = "rds-token"

// DBTokenLifetime is how long an RDS IAM authentication token lets a
// connection open: RDS accepts one for 15 minutes after it is signed.
const DBTokenLifetime = 15 * time.Minute

// emptyHash is the SHA-256 of an empty body, which an RDS token signs.
const emptyHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// DBAuthToken is an RDS IAM authentication token for user at host:port
// in region, signed locally at t with keys: a presigned rds-db:connect
// request, without its scheme, as `aws rds generate-db-auth-token` and
// every AWS SDK's RDS auth helper print it. Signing calls nothing, so the
// token says nothing about whether the identity may connect; the
// database decides that when it is used.
func DBAuthToken(keys Keys, host string, port int, user, region string, t time.Time) (string, error) {
	switch {
	case host == "" || strings.ContainsAny(host, "/?#@ \t\r\n"):
		return "", errors.New("rds-token: --host must be the database's host name")
	case port < 1 || port > 65535:
		return "", errors.New("rds-token: --port must be from 1 to 65535")
	case user == "":
		return "", errors.New("rds-token: --user is required")
	case !regionRE.MatchString(region):
		return "", errors.New("rds-token: a region is required (--region, AWS_REGION or AWS_DEFAULT_REGION)")
	case keys.AccessKeyID == "" || keys.SecretAccessKey == "":
		return "", ErrNoBaseIdentity
	}
	u := &url.URL{Scheme: "https", Host: net.JoinHostPort(host, strconv.Itoa(port)), Path: "/",
		RawQuery: url.Values{"Action": {"connect"}, "DBUser": {user}}.Encode()}
	signed := sigv4.Presign("GET", u, sigv4.Key{ID: keys.AccessKeyID, Secret: keys.SecretAccessKey, Token: keys.SessionToken},
		region, "rds-db", t, DBTokenLifetime, emptyHash)
	return strings.TrimPrefix(signed.String(), "https://"), nil
}

// rdsTokenCommand is the rds-token subcommand: it resolves the daemon's
// own AWS identity through the same chain as the rest of the package and
// prints a token. Its errors name what went wrong, never a credential.
func rdsTokenCommand(ctx context.Context, args []string, a *Ambient, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(RDSToken, flag.ContinueOnError)
	fs.SetOutput(stderr)
	host := fs.String("host", "", "the database's host name, as the client connects to it")
	port := fs.Int("port", 5432, "the database's port")
	user := fs.String("user", "", "the database user, which must be granted rds_iam")
	region := fs.String("region", "", "the database's region (default AWS_REGION, then AWS_DEFAULT_REGION)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "rds-token: unexpected argument", fs.Arg(0))
		return 2
	}
	if *region == "" {
		if *region = a.getenv("AWS_REGION"); *region == "" {
			*region = a.getenv("AWS_DEFAULT_REGION")
		}
	}
	keys, err := a.Keys(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "rds-token:", err)
		return 1
	}
	token, err := DBAuthToken(keys, *host, *port, *user, *region, a.now())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, token)
	return 0
}
