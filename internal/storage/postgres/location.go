package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/open-conduit/open-conduit/storage"
)

// A location is a PostgreSQL connection string, as a URL
// (postgres://user@db.example:5432/conduit?search_path=oc&sslmode=verify-full)
// or in keyword/value form (host=db.example dbname=conduit search_path=oc).
// It names one state: a schema in a database on a server. Every part of that
// identity must be in the location itself, so it names the same state from
// every host and every process:
//
//   - host and dbname are required; the server's port is the location's, or
//     5432, and a location without one is refused while PGPORT or PGSERVICE
//     is set, since either would move it.
//   - search_path names the schema, and only it: exactly one unquoted name of
//     lower-case letters, digits and underscores, not starting with pg_. The
//     store creates it when it is absent. Anything else (no search_path, a
//     list, $user, a search_path in options or PGOPTIONS) would make the
//     schema depend on the user, on which schemas exist or on the
//     environment, so it is refused.
//   - service and servicefile are refused: a service file is each host's own.
//   - Several hosts are accepted only with target_session_attrs=read-write
//     or primary, so the one connected to is the writable primary of one
//     cluster, and not whichever answers first.
//
// A loopback host or a Unix socket names a server through each host's own
// interface, which is how a per-host proxy to a managed database (Cloud SQL's
// or RDS's) is reached; it is the operator's to make every host's lead to the
// same server. Credentials and TLS settings may come from the environment
// (PGPASSWORD, PGPASSFILE, PGSSLMODE), and a password must: a location
// holding one (in the URL's user information, or password or sslpassword) is
// refused, because the location is stored and shown. A password that
// changes (a short-lived token) comes from a storage.Credential instead
// (password), asked each time a connection opens; it replaces any the
// environment gives. Credentials decide
// whether a connection is allowed, not which state it reaches.
//
// pool_max_conns, pgxpool's own parameter, bounds the connections one Store
// opens; it is MaxConns when absent, and at least 2, so a lease renewal or a
// View always has a connection beside a writer. That is the busy footprint:
// a connection idle for connIdle is closed, so an idle holder keeps the one
// its lease renewal uses, and a standby none between its attempts
// (Store.AcquireInstance).
type location struct {
	config *pgx.ConnConfig
	schema string
	conns  int
	// described names the state without credentials, for messages.
	described string
	// password, when set, is asked for the password as each connection
	// opens.
	password *password
}

// password is the source a backend bound with WithCredential takes its
// password from. A pointer, so the backend values holding one stay
// comparable.
type password struct{ get storage.Credential }

// parseWith is parseLocation for a backend whose connections take their
// password from p, when it is set.
func parseWith(loc string, p *password) (location, error) {
	l, err := parseLocation(loc)
	if err == nil && p != nil && p.get != nil {
		l.password = p
	}
	return l, err
}

// schemaName is the schema names a location may give.
var schemaName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

func invalid(format string, args ...any) error {
	return fmt.Errorf("postgres: "+format+": %w", append(args, storage.ErrInvalid)...)
}

// parseLocation resolves a location, refusing one that could name different
// state from another host or process.
func parseLocation(loc string) (location, error) {
	if strings.TrimSpace(loc) == "" {
		return location{}, invalid("an empty location names no database")
	}
	explicit, err := explicitSettings(loc)
	if err != nil {
		return location{}, err
	}
	// A location is written to storage.json and the restore journal, and
	// printed in errors, reports and logs, so it must hold no secret: a
	// password comes from PGPASSWORD or a password file, and a key's
	// passphrase from the environment, as for any libpq client.
	for _, key := range []string{"password", "sslpassword"} {
		if _, ok := explicit[key]; ok {
			return location{}, invalid("the location holds a %s, which would be written to storage.json and shown in messages: give it through PGPASSWORD or PGPASSFILE instead", key)
		}
	}
	for _, key := range []string{"service", "servicefile"} {
		if _, ok := explicit[key]; ok {
			return location{}, invalid("the location names a %s, which each host resolves from its own files: give host, port and dbname instead", key)
		}
	}
	if explicit["host"] == "" {
		return location{}, invalid("the location names no host, so each process would use its own PGHOST or default socket")
	}
	if explicit["dbname"] == "" {
		return location{}, invalid("the location names no database (dbname), so each process would use its own PGDATABASE or user name")
	}
	if explicit["port"] == "" && (os.Getenv("PGPORT") != "" || os.Getenv("PGSERVICE") != "") {
		return location{}, invalid("the location names no port while PGPORT or PGSERVICE is set, which would choose it: give the port")
	}
	schema, ok := explicit["search_path"]
	if !ok {
		return location{}, invalid("the location names no schema: add search_path=NAME, the one schema the state lives in")
	}
	if !schemaName.MatchString(schema) || strings.HasPrefix(schema, "pg_") {
		return location{}, invalid("search_path %q must be one schema name of lower-case letters, digits and underscores, not starting with pg_", schema)
	}
	hosts := strings.Split(explicit["host"], ",")
	if len(hosts) > 1 {
		switch explicit["target_session_attrs"] {
		case "read-write", "primary":
		default:
			return location{}, invalid("the location names %d hosts without target_session_attrs=read-write or primary, so the state would be on whichever answered first", len(hosts))
		}
	}
	config, err := pgx.ParseConfig(loc)
	if err != nil {
		// pgx's error repeats the connection string, password and all.
		return location{}, invalid("the location is not a PostgreSQL connection string")
	}
	if strings.Contains(config.RuntimeParams["options"], "search_path") {
		return location{}, invalid("options (or PGOPTIONS) sets a search_path besides the location's own")
	}
	conns := MaxConns
	if v, ok := config.RuntimeParams["pool_max_conns"]; ok {
		delete(config.RuntimeParams, "pool_max_conns")
		n, err := strconv.Atoi(v)
		if err != nil || n < 2 {
			return location{}, invalid("pool_max_conns %q must be a whole number of at least 2", v)
		}
		conns = n
	}
	config.RuntimeParams["search_path"] = schema
	if config.RuntimeParams["application_name"] == "" {
		config.RuntimeParams["application_name"] = "open-conduit"
	}
	return location{
		config:    config,
		schema:    schema,
		conns:     conns,
		described: fmt.Sprintf("schema %s of database %s on %s", schema, explicit["dbname"], explicit["host"]),
	}, nil
}

// connIdle is how long a connection may sit unused in the pool before it is
// closed. The pool hands out the connection used last, so the ones beyond
// what the daemon uses at once go idle and close, while the one a lease
// renewal takes every few seconds stays open: it is longer than the renewal
// interval, so an idle holder neither keeps its busy connections nor
// reconnects to renew. A variable so the tests can shorten it.
var connIdle = 30 * time.Second

// open connects a pool bounded at the location's limit, each session's
// idle transactions bounded by idleTimeout, and its unused connections
// closed after connIdle.
func (l location) open() *sql.DB {
	config := l.config.Copy()
	config.RuntimeParams["idle_in_transaction_session_timeout"] = strconv.FormatInt(idleTimeout.Milliseconds(), 10)
	var opts []stdlib.OptionOpenDB
	if l.password != nil {
		opts = append(opts, stdlib.OptionBeforeConnect(l.withPassword))
	}
	db := stdlib.OpenDB(*config, opts...)
	db.SetMaxOpenConns(l.conns)
	db.SetMaxIdleConns(l.conns)
	db.SetConnMaxIdleTime(connIdle)
	return db
}

// withPassword gives a connection about to open the password its source
// gives now, so one that has changed since the last connection is used
// with no restart. The source's error is the host's, which carries no part of
// the value; nothing here repeats the value or the connection string.
func (l location) withPassword(ctx context.Context, c *pgx.ConnConfig) error {
	v, err := l.password.get(ctx)
	if err != nil {
		return fmt.Errorf("postgres: no password for %s: %w", l.described, err)
	}
	if v == "" {
		return fmt.Errorf("postgres: the password source for %s gave an empty password", l.described)
	}
	c.Password = v
	return nil
}

// releaseIdle closes db's unused connections now, keeping its limits.
func (l location) releaseIdle(db *sql.DB) {
	db.SetMaxIdleConns(0)
	db.SetMaxIdleConns(l.conns)
}

// explicitSettings are the settings the connection string itself gives, by
// their keyword/value names, before any environment or default fills in the
// rest.
func explicitSettings(loc string) (map[string]string, error) {
	if strings.HasPrefix(loc, "postgres://") || strings.HasPrefix(loc, "postgresql://") {
		u, err := url.Parse(loc)
		if err != nil {
			return nil, invalid("the location is not a PostgreSQL URL")
		}
		out := map[string]string{}
		if _, set := u.User.Password(); set {
			out["password"] = ""
		}
		var hosts, ports []string
		for _, hp := range strings.Split(u.Host, ",") {
			if hp == "" {
				continue
			}
			host, port := hp, ""
			if i := strings.LastIndex(hp, ":"); i >= 0 && !strings.HasSuffix(hp, "]") {
				host, port = hp[:i], hp[i+1:]
			}
			hosts = append(hosts, strings.Trim(host, "[]"))
			if port != "" {
				ports = append(ports, port)
			}
		}
		if len(hosts) > 0 {
			out["host"] = strings.Join(hosts, ",")
		}
		if len(ports) > 0 {
			out["port"] = strings.Join(ports, ",")
		}
		if db := strings.TrimPrefix(u.Path, "/"); db != "" {
			out["dbname"] = db
		}
		for k, vs := range u.Query() {
			if len(vs) != 1 {
				return nil, invalid("the location gives %s more than once", k)
			}
			if k == "database" {
				k = "dbname"
			}
			out[k] = vs[0]
		}
		return out, nil
	}
	return keywordValues(loc)
}

// keywordValues parses libpq's keyword/value form: key = value pairs
// separated by spaces, a value optionally single-quoted, with \' and \\
// escaping a quote and a backslash.
func keywordValues(s string) (map[string]string, error) {
	out := map[string]string{}
	i := 0
	skip := func() {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
			i++
		}
	}
	for {
		skip()
		if i >= len(s) {
			return out, nil
		}
		start := i
		for i < len(s) && s[i] != '=' && s[i] != ' ' && s[i] != '\t' {
			i++
		}
		key := s[start:i]
		skip()
		if key == "" || i >= len(s) || s[i] != '=' {
			return nil, invalid("the location is not a PostgreSQL connection string")
		}
		i++
		skip()
		var value strings.Builder
		if i < len(s) && s[i] == '\'' {
			i++
			closed := false
			for i < len(s) {
				c := s[i]
				if c == '\\' && i+1 < len(s) {
					value.WriteByte(s[i+1])
					i += 2
					continue
				}
				if c == '\'' {
					i++
					closed = true
					break
				}
				value.WriteByte(c)
				i++
			}
			if !closed {
				return nil, invalid("the location has an unterminated quoted value")
			}
		} else {
			for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\n' && s[i] != '\r' {
				if s[i] == '\\' && i+1 < len(s) {
					value.WriteByte(s[i+1])
					i += 2
					continue
				}
				value.WriteByte(s[i])
				i++
			}
		}
		if key == "database" {
			key = "dbname"
		}
		if _, dup := out[key]; dup {
			return nil, invalid("the location gives %s more than once", key)
		}
		out[key] = value.String()
	}
}
