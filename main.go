package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type Target struct {
	Host         string `json:"host"`
	Installation string `json:"installation"`
	Service      string `json:"service"`
	Check        string `json:"check"`
}

type Config struct {
	Target
	URL      string `json:"url"`
	Expect   string `json:"expect"`
	Timeout  string `json:"timeout"`
	ValidFor string `json:"valid_for"`
}

func main() {
	if len(os.Args) >= 2 {
		switch os.Args[1] {
		case "plan":
			os.Exit(runPlan(os.Args[2:], os.Stdout, os.Stderr))
		case "apply":
			os.Exit(runApply(os.Args[2:], os.Stdout, os.Stderr))
		case "follow":
			os.Exit(runFollow(os.Args[2:], os.Stdout, os.Stderr))
		case "attempt":
			os.Exit(runAttempt(os.Args[2:], os.Stdout, os.Stderr))
		case "validate":
			os.Exit(runValidate(os.Args[2:], os.Stdout, os.Stderr))
		case "runner":
			os.Exit(runRunner(os.Args[2:]))
		case "serve":
			os.Exit(runServe(os.Args[2:]))
		case "change":
			os.Exit(runChange(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		case "recheck":
			os.Exit(runRecheck(os.Args[2:], os.Stdout, os.Stderr))
		case "disk":
			os.Exit(runDisk(os.Args[2:], os.Stdout, os.Stderr))
		case "version", "-version", "--version":
			fmt.Fprintln(os.Stdout, versionString())
			os.Exit(0)
		}
	}
	asJSON := flag.Bool("json", false, "print the observation as JSON")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage:")
		fmt.Fprintln(os.Stderr, "  khnum [-json] FILE")
		fmt.Fprintln(os.Stderr, "  khnum serve -config FILE [-db PATH] [-listen 127.0.0.1:8090] [-remote-origin HTTPS_ORIGIN] [-token-file PATH] [-read-only-token-file PATH] [-probe-list FILE -probe-token-file PATH]")
		fmt.Fprintln(os.Stderr, "  khnum recheck [-server URL] [-token-file PATH] [-json] [-wait=true] CHECK_ID")
		fmt.Fprintln(os.Stderr, "  khnum recheck [-server URL] [-token-file PATH] [-json] -id OPERATION_ID")
		fmt.Fprintln(os.Stderr, "  khnum recheck [-server URL] [-token-file PATH] [-json] -list [-check CHECK_ID] [-limit 20]")
		fmt.Fprintln(os.Stderr, "  khnum change show|plan|propose|result|events [-server URL] [-token-file PATH] ...")
		fmt.Fprintln(os.Stderr, "  khnum runner -list FILE -allow CIDRS [-panel ORIGIN -token-file PATH] [-alerts FILE] [-db PATH]")
		fmt.Fprintln(os.Stderr, "  khnum disk [-json] [-send] [-resources | -state sleeping|stopped] FILE")
		fmt.Fprintln(os.Stderr, "  khnum validate FILE")
		fmt.Fprintln(os.Stderr, "  khnum plan [--basis STATE.json] [--policy POLICY.json [--proposed-policy NEW.json]] FILE")
		fmt.Fprintln(os.Stderr, "  khnum apply --id ID --role ROLE --accept SCOPE [--policy POLICY.json] [--actor WHO] FILE")
		fmt.Fprintln(os.Stderr, "  khnum attempt ID")
		fmt.Fprintln(os.Stderr, "  khnum follow --repository REPOSITORY --path FILE [--branch main] [--policy POLICY.json] [--schedule SCHEDULE.json]")
		fmt.Fprintln(os.Stderr, "  khnum version")
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	data, err := os.ReadFile(flag.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	result, err := check(data)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if *asJSON {
		err = json.NewEncoder(os.Stdout).Encode(result)
	} else {
		_, err = fmt.Fprintln(os.Stdout, result)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if result.Outcome != "ok" {
		os.Exit(1)
	}
}

func runServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	listPath := fs.String("probe-list", "", "trusted runner list file")
	probeToken := fs.String("probe-token-file", "", "runner bearer token file")
	configPath := fs.String("config", "", "path to trusted local panel config JSON")
	dbPath := fs.String("db", "khnum.db", "path to SQLite database file")
	remoteOrigin := fs.String("remote-origin", "", "serve only OIDC sessions behind this HTTPS origin")
	listenAddr := fs.String("listen", "127.0.0.1:8090", "loopback listen address")
	tokenFile := fs.String("token-file", "", "optional path to write the session token (mode 0600)")
	readOnlyTokenFile := fs.String("read-only-token-file", "", "optional path to write a read-only session token (mode 0600)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *configPath == "" || fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "Usage: khnum serve -config FILE [-db PATH] [-listen 127.0.0.1:8090] [-remote-origin HTTPS_ORIGIN] [-token-file PATH] [-read-only-token-file PATH] [-probe-list FILE -probe-token-file PATH]")
		return 2
	}
	if err := validateLoopbackAddr(*listenAddr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	data, err := os.ReadFile(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	inbox, cfg, err := newProbeInbox(data, *listPath, *probeToken)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	store, err := OpenStore(*dbPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	defer store.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err = inbox.restore(ctx, store, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	srv, err := NewServer(cfg, store, "", nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	inbox.attach(srv)
	if *remoteOrigin != "" {
		if *tokenFile != "" || *readOnlyTokenFile != "" {
			fmt.Fprintln(os.Stderr, "remote mode does not accept local token flags")
			return 2
		}
		client := &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		srv.remote, err = configureRemote(ctx, *remoteOrigin, client, cfg.Declaration != nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	}
	rechecks := NewRecheckManager(ctx, cfg, store, nil)
	srv.SetRecheckManager(rechecks)
	srv.runs = NewOperationRuns(ctx, store, nil, log.New(os.Stderr, "khnum: ", log.LstdFlags))

	var roToken string
	if *readOnlyTokenFile != "" {
		roToken, err = generateRandomToken()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		srv.SetReadOnlyToken(roToken)
	}

	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}

	if *tokenFile != "" {
		if err := writeTokenFile(*tokenFile, srv.Token()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			ln.Close()
			return 2
		}
	}
	if *readOnlyTokenFile != "" {
		if err := writeTokenFile(*readOnlyTokenFile, roToken); err != nil {
			fmt.Fprintln(os.Stderr, err)
			ln.Close()
			return 2
		}
	}

	if err := srv.runs.Resume(cfg.Operations); err != nil {
		fmt.Fprintln(os.Stderr, err)
		ln.Close()
		return 2
	}
	sched := NewScheduler(cfg, store, log.New(os.Stderr, "khnum: ", log.LstdFlags))
	schedDone := make(chan struct{})
	go func() {
		defer close(schedDone)
		sched.Run(ctx)
	}()

	httpServer := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	fmt.Fprintf(os.Stderr, "khnum panel listening on http://%s\n", ln.Addr().String())
	if *tokenFile != "" {
		fmt.Fprintf(os.Stderr, "session token written to %s\n", *tokenFile)
	} else if srv.remote == nil {
		fmt.Fprintf(os.Stderr, "session token: %s\n", srv.Token())
	}

	serveErr := make(chan error, 1)
	go func() {
		err := httpServer.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		<-schedDone
		rechecks.Wait()
		srv.runs.Wait()
		if err := <-serveErr; err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	case err := <-serveErr:
		stop()
		<-schedDone
		rechecks.Wait()
		srv.runs.Wait()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
}

func writeTokenFile(path, token string) error { return writePrivateFile(path, []byte(token+"\n")) }

func writePrivateFile(path string, data []byte) error {
	return writeFileWithMode(path, data, 0o600)
}

func writeFileWithMode(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".khnum-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func check(data []byte) (Observation, error) {
	var c Config
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&c) != nil || d.Decode(new(any)) != io.EOF {
		return Observation{}, fmt.Errorf("expected one JSON check with known fields")
	}
	if strings.TrimSpace(c.Service) == "" {
		return Observation{}, fmt.Errorf("service is required")
	}
	timeout, validFor, err := validateCheckFields(c.Target, c.URL, c.Expect, c.Timeout, c.ValidFor)
	if err != nil {
		return Observation{}, err
	}
	result := observe(c, timeout, validFor)
	result.Revision = fmt.Sprintf("%x", sha256.Sum256(data))
	return result, nil
}
