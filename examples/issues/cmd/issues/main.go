// Issues runs the issues example app against dive serve.
//
// Usage:
//
//	issues serve [-listen addr] [-dive url]
//	issues start [-app url] [-dive url] [-tenant t] [-user u] [-role r] [-reason text] [-title text]
//
// The serve subcommand serves the app on addr, 127.0.0.1:8080 by default.
// POST /runs starts a file_issue run on the dive serve at url, by default
// DIVE_URL or http://127.0.0.1:8081, and keeps a run record of who started
// it and why until it ends. /dive/tools/ serves the app's Dive tools,
// which refuse a token whose run has no open record. Tokens are verified
// with the PEM public key in the file named by APP_PUBLIC_KEY and the
// issuer in APP_ISSUER. Unless DIVE_ENV is production, development tokens
// are accepted too and the development key is required; in production,
// APP_PUBLIC_KEY is required.
//
// The start subcommand asks the app at -app, by default APP_URL or
// http://127.0.0.1:8080, to start a run, then follows the run on dive
// serve, prints its entries as they arrive, and prints the plan's result.
//
// Both sign tokens with the PEM private key in the file named by
// APP_PRIVATE_KEY, or with the development key when APP_PRIVATE_KEY is
// unset.
package main

import (
	"bytes"
	"context"
	"crypto"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	dive "github.com/loon-rocks/dive-go"
	"github.com/loon-rocks/dive-go/examples/issues"
	"github.com/loon-rocks/dive-go/examples/issues/plans"
	"github.com/loon-rocks/dive-go/token"
	"github.com/loon-rocks/dive-go/tools"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(ctx, os.Args[2:])
	case "start":
		err = start(ctx, os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "issues:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: issues serve [-listen addr] [-dive url] | issues start [-app url] [-dive url] [-tenant t] [-user u] [-role r] [-reason text] [-title text]")
	os.Exit(2)
}

func production() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("DIVE_ENV")), "production")
}

func verifier() (*token.Verifier, error) {
	var appKey crypto.PublicKey
	if path := os.Getenv("APP_PUBLIC_KEY"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if appKey, err = token.ParsePublicKeyPEM(data); err != nil {
			return nil, err
		}
	} else if production() {
		return nil, errors.New("APP_PUBLIC_KEY is required in production")
	}
	v := token.NewVerifier(appKey, token.Issuer(os.Getenv("APP_ISSUER")))
	if !production() {
		dev := token.DevKey()
		if dev.Err() != nil {
			return nil, dev.Err()
		}
		v = v.WithDev(dev)
	}
	return v, v.Err()
}

type startRequest struct {
	issues.Who
	Reason string               `json:"reason"`
	Input  plans.FileIssueInput `json:"input"`
}

type startResponse struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
}

func serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:8080", "address to listen on")
	diveURL := fs.String("dive", envOr("DIVE_URL", "http://127.0.0.1:8081"), "dive serve's address")
	_ = fs.Parse(args)
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	v, err := verifier()
	if err != nil {
		return err
	}
	s, err := signer()
	if err != nil {
		return err
	}
	records := token.NewMemoryRecords()
	runs := &issues.Runs{Client: dive.NewClient(*diveURL), Signer: s, Records: records, Log: log}
	mux := http.NewServeMux()
	mux.Handle("/dive/tools/", issues.DiveTools(issues.NewStore(), log).Handler(tools.HandlerOptions{
		Verifier: v.WithRecords(records),
		Logger:   log,
	}))
	mux.HandleFunc("POST /runs", func(w http.ResponseWriter, r *http.Request) {
		var req startRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		run, err := runs.Start(r.Context(), req.Who, req.Reason, req.Input)
		if err != nil {
			log.ErrorContext(r.Context(), "couldn't start a run", "error", err)
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(startResponse{RunID: run.ID, SessionID: run.SessionID})
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Info("serving", "listen", *listen, "dive", *diveURL, "tools", issues.DiveTools(issues.NewStore(), log).Names())
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func signer() (*token.Signer, error) {
	if path := os.Getenv("APP_PRIVATE_KEY"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		key, err := token.ParsePrivateKeyPEM(data)
		if err != nil {
			return nil, err
		}
		return token.NewSigner(key, token.Issuer(os.Getenv("APP_ISSUER")))
	}
	return token.DevSigner()
}

func start(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("start", flag.ExitOnError)
	appURL := fs.String("app", envOr("APP_URL", "http://127.0.0.1:8080"), "the app's address")
	diveURL := fs.String("dive", envOr("DIVE_URL", "http://127.0.0.1:8081"), "dive serve's address")
	tenant := fs.String("tenant", "acme", "tenant to run as")
	user := fs.String("user", "ada@example.com", "user to run as")
	role := fs.String("role", "admin", "role claim for the app's own check")
	reason := fs.String("reason", "filed from the issues command", "why the run is started, kept in its run record")
	title := fs.String("title", "Login fails on Safari", "the issue's title")
	_ = fs.Parse(args)
	body, err := json.Marshal(startRequest{
		Who:    issues.Who{Tenant: *tenant, User: *user, Role: *role},
		Reason: *reason,
		Input:  plans.FileIssueInput{Title: *title},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(*appURL, "/")+"/runs", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		var msg bytes.Buffer
		_, _ = msg.ReadFrom(resp.Body)
		return fmt.Errorf("the app refused the run: %s: %s", resp.Status, strings.TrimSpace(msg.String()))
	}
	var started startResponse
	if err := json.NewDecoder(resp.Body).Decode(&started); err != nil {
		return err
	}
	fmt.Printf("started run %s\n", started.RunID)
	s, err := signer()
	if err != nil {
		return err
	}
	read, err := s.Reader(token.ReadClaims{Tenant: *tenant, User: *user})
	if err != nil {
		return err
	}
	client := dive.NewClient(*diveURL)
	for entry, err := range client.Entries(ctx, read, started.RunID) {
		if err != nil {
			return err
		}
		fmt.Printf("%d %s %s\n", entry.Seq, entry.Kind, entry.Path)
	}
	result, view, err := plans.New(client).WaitFileIssue(ctx, read, started.RunID)
	if err != nil {
		if view != nil {
			return fmt.Errorf("run %s ended %s: %s: %w", view.ID, view.Status, view.Error, err)
		}
		return err
	}
	out, _ := json.MarshalIndent(result, "", "  ")
	fmt.Println(string(out))
	return nil
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
