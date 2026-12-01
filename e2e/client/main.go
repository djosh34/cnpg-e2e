// Command client is the e2e's application outside the cluster. It gets its
// certificate from the company CA by ACME, then reads and writes through
// GORM with the pgx driver on the rw port only, until it is killed. It
// prints one line per event on stdout:
//
//	<start unix ms> <end unix ms> <what> <address> <result> <detail>
//
// address is the <host>:<port> the client connected to, or - when it has
// none. what is one of:
//
//   - read: a query at -rate a second, 4 by default, through the read pool.
//     ok or fail; the detail is the server's own address and whether it is
//     in recovery, or the error.
//   - write: an insert at -rate a second, through the write pool. ok or
//     fail; the detail is the insert's n and the server's own address, or
//     the error.
//   - connect: a connect to the rw port of one host alone, every 0.25 s for
//     each host, which shows whether rw takes connections. ok or fail.
//   - writes: stopped, once the writes stopped.
//
// Each read, write and connect starts on time, also while earlier ones still
// wait, and may take 10 s.
//
// SIGUSR1 stops the writes. Once every write it started has ended, the line
// "<ms> <ms> writes - stopped" says when; no write is acknowledged after it.
//
// Usage:
//
//	client -name <name> -acme <directory URL> -ca <file> -hosts <host>[,<host>...] [-writes=false] [-rate <reads and writes a second>]
//
// The environment variables EAB_KID and EAB_HMAC hold the EAB key of the
// client's ACME account. The client logs in as orders to the database
// orders, with sslmode=verify-full and target_session_attrs=read-write
// against the rw port 5432 of each host.
package main

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-acme/lego/v4/certcrypto"
	"github.com/go-acme/lego/v4/certificate"
	"github.com/go-acme/lego/v4/challenge/http01"
	"github.com/go-acme/lego/v4/lego"
	"github.com/go-acme/lego/v4/registration"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	rwPort = "5432"
	// connect_timeout of the connection string, per address.
	connectTimeout = 2
	// How long a TCP connect of a connect alone may take, within
	// connect_timeout. A server on the nodes' network answers in
	// milliseconds; a lost node, or a lost primary behind a node's rw port,
	// never does.
	dialTimeout = 500 * time.Millisecond
	// The time one read or write may take, connecting included. A new
	// connection can wait connect_timeout on each rw address.
	attemptTimeout = 10 * time.Second
	every          = 250 * time.Millisecond
	// Where the certificate, its key and the CA go.
	certDir = "/tmp/certs"
)

const createTable = `CREATE TABLE IF NOT EXISTS e2e_writes (
	n bigint PRIMARY KEY,
	at timestamptz NOT NULL DEFAULT now()
)`

// The statements of the reads and writes. The write takes @n as a named
// argument.
const (
	insertRow = `INSERT INTO e2e_writes (n) VALUES (@n) RETURNING host(inet_server_addr())`
	readRow   = `SELECT host(inet_server_addr()), pg_is_in_recovery()`
)

// At 4 reads a second, enough connections for every read of the last 10 s
// while connects or commits wait. At a high rate the reads and writes that wait
// for a connection queue, and those that wait over attemptTimeout fail.
const maxConns = 40

func main() {
	if err := run(); err != nil {
		warn("client: %v", err)
		os.Exit(1)
	}
}

// warn prints to stderr; a client that cannot print stops.
func warn(format string, args ...any) {
	if _, err := fmt.Fprintf(os.Stderr, format+"\n", args...); err != nil {
		os.Exit(1)
	}
}

func run() error {
	name := flag.String("name", "", "the client's host name, the certificate's only name")
	directory := flag.String("acme", "", "the ACME directory URL of the company CA")
	caFile := flag.String("ca", "", "the company CA, in PEM")
	hostList := flag.String("hosts", "", "the database hosts, separated by commas")
	writes := flag.Bool("writes", true, "write at -rate a second")
	rate := flag.Int("rate", 4, "the reads a second, and the writes a second")
	flag.Parse()
	if *name == "" || *directory == "" || *caFile == "" || *hostList == "" || flag.NArg() != 0 {
		flag.Usage()
		return errors.New("-name, -acme, -ca and -hosts are needed")
	}
	if *rate < 1 || *rate > 1000000 {
		flag.Usage()
		return errors.New("-rate is 1 to 1000000 a second")
	}
	hosts := strings.Split(*hostList, ",")

	if err := obtainCertificate(*name, *directory, *caFile); err != nil {
		return fmt.Errorf("certificate of %s: %w", *name, err)
	}
	// Reads and writes each have their own pool, so writes that wait for a
	// standby to confirm their commit cannot take every connection from the
	// reads.
	readPool, err := openGORM(hosts)
	if err != nil {
		return err
	}
	defer readPool.close()
	writePool, err := openGORM(hosts)
	if err != nil {
		return err
	}
	defer writePool.close()
	var alone []*pgx.ConnConfig
	for _, host := range hosts {
		cc, err := connConfig([]string{host})
		if err != nil {
			return err
		}
		alone = append(alone, cc)
	}
	if err := ensureTable(context.Background(), writePool); err != nil {
		return err
	}

	stopWrites := make(chan os.Signal, 1)
	signal.Notify(stopWrites, syscall.SIGUSR1)
	var loops sync.WaitGroup
	interval := time.Second / time.Duration(*rate)
	loops.Go(func() { repeat(interval, nil, func() { read(readPool) }) })
	if *writes {
		loops.Go(func() {
			repeat(interval, stopWrites, func() { write(writePool) })
			now := time.Now()
			logLine(now, now, "writes", "-", "stopped", "")
		})
	}
	for _, cc := range alone {
		loops.Go(func() { repeat(every, nil, func() { connectAlone(cc) }) })
	}
	loops.Wait()
	return nil
}

// obtainCertificate registers an ACME account with the EAB key and gets a
// certificate for name, answering the http-01 challenge on port 80. It
// writes tls.crt, tls.key and ca.crt into certDir.
func obtainCertificate(name, directory, caFile string) error {
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return fmt.Errorf("no certificate in %s", caFile)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	account := &user{key: key}
	config := lego.NewConfig(account)
	config.CADirURL = directory
	config.Certificate.KeyType = certcrypto.EC256
	config.HTTPClient = &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
	}
	client, err := lego.NewClient(config)
	if err != nil {
		return err
	}
	if err := client.Challenge.SetHTTP01Provider(http01.NewProviderServer("", "80")); err != nil {
		return err
	}
	account.registration, err = client.Registration.RegisterWithExternalAccountBinding(registration.RegisterEABOptions{
		TermsOfServiceAgreed: true,
		Kid:                  os.Getenv("EAB_KID"),
		HmacEncoded:          os.Getenv("EAB_HMAC"),
	})
	if err != nil {
		return fmt.Errorf("registering the ACME account: %w", err)
	}
	cert, err := client.Certificate.Obtain(certificate.ObtainRequest{Domains: []string{name}})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(certDir, 0o700); err != nil {
		return err
	}
	return errors.Join(
		os.WriteFile(filepath.Join(certDir, "tls.crt"), cert.Certificate, 0o600),
		os.WriteFile(filepath.Join(certDir, "tls.key"), cert.PrivateKey, 0o600),
		os.WriteFile(filepath.Join(certDir, "ca.crt"), ca, 0o600),
	)
}

// user is the ACME account.
type user struct {
	key          crypto.PrivateKey
	registration *registration.Resource
}

func (u *user) GetEmail() string                        { return "" }
func (u *user) GetRegistration() *registration.Resource { return u.registration }
func (u *user) GetPrivateKey() crypto.PrivateKey        { return u.key }

// dsn is the connection to the rw port of the hosts, logging in as orders
// with the certificate.
func dsn(hosts []string) string {
	return fmt.Sprintf("host=%s port=%s user=orders dbname=orders sslmode=verify-full"+
		" sslrootcert=%s sslcert=%s sslkey=%s connect_timeout=%d",
		strings.Join(hosts, ","), rwPort,
		filepath.Join(certDir, "ca.crt"), filepath.Join(certDir, "tls.crt"), filepath.Join(certDir, "tls.key"),
		connectTimeout)
}

// connConfig is the connection to the rw port of the hosts. Each TCP
// connect may take dialTimeout.
func connConfig(hosts []string) (*pgx.ConnConfig, error) {
	cc, err := pgx.ParseConfig(dsn(hosts))
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: dialTimeout}
	cc.DialFunc = dialer.DialContext
	cc.LookupFunc = lookup
	return cc, nil
}

// hostOf names each IP a lookup gave by its host, so that a connection's
// remote address reads as the <host>:<port> it was for.
var hostOf = struct {
	sync.Mutex
	ip map[string]string
}{ip: map[string]string{}}

func lookup(ctx context.Context, host string) ([]string, error) {
	addrs, err := net.DefaultResolver.LookupHost(ctx, host)
	hostOf.Lock()
	defer hostOf.Unlock()
	for _, a := range addrs {
		hostOf.ip[a] = host
	}
	return addrs, err
}

func address(pgConn *pgconn.PgConn) string {
	remote := pgConn.Conn().RemoteAddr().String()
	ap, err := netip.ParseAddrPort(remote)
	if err != nil {
		return remote
	}
	hostOf.Lock()
	defer hostOf.Unlock()
	host, ok := hostOf.ip[ap.Addr().Unmap().String()]
	if !ok {
		return remote
	}
	return net.JoinHostPort(host, strconv.Itoa(int(ap.Port())))
}

// ensureTable creates the table of the writes, trying once a second.
func ensureTable(ctx context.Context, p gormPool) error {
	for {
		try, cancel := context.WithTimeout(ctx, attemptTimeout)
		err := p.exec(try, createTable)
		cancel()
		if err == nil {
			return nil
		}
		warn("client: creating e2e_writes: %s", oneLine(err))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// repeat starts attempt every interval, each in its own goroutine, until
// stop gets a signal, and returns once every attempt it started has ended.
// A nil stop never does. The attempts are not canceled: each ends within
// attemptTimeout and logs what it got.
func repeat(interval time.Duration, stop <-chan os.Signal, attempt func()) {
	var attempts sync.WaitGroup
	defer attempts.Wait()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		attempts.Go(attempt)
		select {
		case <-stop:
			return
		case <-tick.C:
		}
	}
}

func read(p gormPool) {
	var server string
	var recovery bool
	attempt("read", func(ctx context.Context) (string, string, error) {
		addr, err := p.row(ctx, readRow, nil, &server, &recovery)
		return addr, fmt.Sprintf("%s recovery=%t", server, recovery), err
	})
}

// lastN is the n of the last write. Each write's n is the time it started
// in µs, or one more than the last n when that is later, so that writes
// started in the same µs still each get their own row.
var lastN atomic.Int64

func write(p gormPool) {
	now := time.Now().UnixMicro()
	var n int64
	for {
		last := lastN.Load()
		n = max(now, last+1)
		if lastN.CompareAndSwap(last, n) {
			break
		}
	}
	var server string
	attempt("write", func(ctx context.Context) (string, string, error) {
		addr, err := p.row(ctx, insertRow, map[string]any{"n": n}, &server)
		return addr, fmt.Sprintf("%d %s", n, server), err
	})
}

// attempt runs one read or write and logs it with the address of the
// connection it ran on.
func attempt(what string, run func(context.Context) (addr, detail string, err error)) {
	ctx, cancel := context.WithTimeout(context.Background(), attemptTimeout)
	defer cancel()
	start := time.Now()
	addr, detail, err := run(ctx)
	if err != nil {
		logLine(start, time.Now(), what, addr, "fail", oneLine(err))
		return
	}
	logLine(start, time.Now(), what, addr, "ok", detail)
}

// connectAlone connects to the rw port of one host and closes the
// connection at once.
func connectAlone(cc *pgx.ConnConfig) {
	ctx, cancel := context.WithTimeout(context.Background(), attemptTimeout)
	defer cancel()
	start := time.Now()
	addr := net.JoinHostPort(cc.Host, rwPort)
	conn, err := pgx.ConnectConfig(ctx, cc.Copy())
	if err == nil {
		err = conn.Close(ctx)
	}
	if err != nil {
		logLine(start, time.Now(), "connect", addr, "fail", oneLine(err))
		return
	}
	logLine(start, time.Now(), "connect", addr, "ok", "")
}

var out sync.Mutex

func logLine(start, end time.Time, what, address, result, detail string) {
	out.Lock()
	defer out.Unlock()
	// A lost line would hide an acknowledged write, so a failed print ends the client.
	if _, err := fmt.Printf("%d %d %s %s %s %s\n", start.UnixMilli(), end.UnixMilli(), what, address, result, detail); err != nil {
		warn("client: writing stdout: %v", err)
		os.Exit(1)
	}
}

func oneLine(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}
