package postgres_test

import (
	"bytes"
	"context"
	"database/sql"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// stallingLink forwards connections to the server the tests run against,
// until a client sends a statement holding the text stallAt names. From then
// it holds back everything the server answers, that statement's answer
// included, until resume: what a link that has stalled, or a client that has
// stopped reading, looks like from the server. The server has run the
// statement and waits for the next, so the session is idle in its
// transaction for as long as the link holds.
type stallingLink struct {
	ln              net.Listener
	network, target string
	mu              sync.Mutex
	flowing         *sync.Cond
	at              []byte
	held            bool
	// stalled is closed when the statement has gone by.
	stalled chan struct{}
}

func newStallingLink(t *testing.T, dsn string) *stallingLink {
	t.Helper()
	config, err := pgconn.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	l := &stallingLink{network: "tcp", target: net.JoinHostPort(config.Host, strconv.Itoa(int(config.Port))), stalled: make(chan struct{})}
	if strings.HasPrefix(config.Host, "/") {
		l.network, l.target = "unix", config.Host+"/.s.PGSQL."+strconv.Itoa(int(config.Port))
	}
	l.flowing = sync.NewCond(&l.mu)
	if l.ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		l.resume()
		l.ln.Close()
	})
	go func() {
		for {
			c, err := l.ln.Accept()
			if err != nil {
				return
			}
			go l.serve(c)
		}
	}()
	return l
}

// through is location reached over the link, in the clear so the link can
// read the statements, with app as its sessions' application_name.
func (l *stallingLink) through(t *testing.T, location, app string) string {
	t.Helper()
	host, port, _ := net.SplitHostPort(l.ln.Addr().String())
	if strings.HasPrefix(location, "postgres://") || strings.HasPrefix(location, "postgresql://") {
		u, err := url.Parse(location)
		if err != nil {
			t.Fatal(err)
		}
		u.Host = l.ln.Addr().String()
		q := u.Query()
		q.Del("host")
		q.Del("port")
		q.Set("sslmode", "disable")
		q.Set("application_name", app)
		u.RawQuery = q.Encode()
		return u.String()
	}
	return location + " host=" + host + " port=" + port + " sslmode=disable application_name=" + app
}

// stallAt arms the link: it stalls once a client sends text.
func (l *stallingLink) stallAt(text string) {
	l.mu.Lock()
	l.at = []byte(text)
	l.mu.Unlock()
}

func (l *stallingLink) resume() {
	l.mu.Lock()
	l.held = false
	l.flowing.Broadcast()
	l.mu.Unlock()
}

func (l *stallingLink) serve(client net.Conn) {
	defer client.Close()
	server, err := net.Dial(l.network, l.target)
	if err != nil {
		return
	}
	defer server.Close()
	done := make(chan struct{}, 2)
	go func() {
		defer func() { done <- struct{}{} }()
		// seen keeps the end of what went by, for text split over two reads.
		var seen []byte
		buf := make([]byte, 32<<10)
		for {
			n, err := client.Read(buf)
			if n > 0 {
				l.mu.Lock()
				if l.at != nil {
					seen = append(seen, buf[:n]...)
					if bytes.Contains(seen, l.at) {
						// Held before the server has the statement, so its
						// answer can't get past.
						l.at, l.held = nil, true
						close(l.stalled)
					} else if keep := len(l.at) - 1; len(seen) > keep {
						seen = append(seen[:0], seen[len(seen)-keep:]...)
					}
				}
				l.mu.Unlock()
				if _, werr := server.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		buf := make([]byte, 32<<10)
		for {
			n, err := server.Read(buf)
			if n > 0 {
				l.mu.Lock()
				for l.held {
					l.flowing.Wait()
				}
				l.mu.Unlock()
				if _, werr := client.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	<-done
}

// idlePast waits until the server has counted app's session idle in its
// transaction for longer than limit, or has ended the transaction, and
// reports which: the server's own clock and its own view of the session.
func idlePast(t *testing.T, dsn, app string, limit time.Duration) (idle bool) {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		var open, past int
		if err := db.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE state = 'idle in transaction' AND clock_timestamp() - state_change > $2::bigint * interval '1 millisecond')
			FROM pg_stat_activity WHERE application_name = $1 AND xact_start IS NOT NULL`, app, limit.Milliseconds()).Scan(&open, &past); err != nil {
			t.Fatalf("reading the server's sessions: %v", err)
		}
		if open == 0 || past > 0 {
			return past > 0
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("the server never showed %s's session idle in its transaction past %s", app, limit)
		}
	}
}
