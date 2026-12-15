// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	outDir := flag.String("out-dir", "", "Directory to write ca.pem and server.json")
	token := flag.String("token", defaultToken, "Expected bearer token")
	org := flag.String("org", "sandbox-org", "Seeded organization name")
	flag.Parse()

	if *outDir == "" {
		fmt.Fprintln(os.Stderr, "--out-dir is required")
		os.Exit(1)
	}
	if err := os.MkdirAll(*outDir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "failed to create out-dir: %v\n", err)
		os.Exit(1)
	}

	fake := NewFakeTFE(*token, *org)
	srv, baseURL, caPEM, err := StartHTTPS(fake)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to start fake TFE server: %v\n", err)
		os.Exit(1)
	}

	caPath := filepath.Join(*outDir, "ca.pem")
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write CA cert: %v\n", err)
		os.Exit(1)
	}

	info := map[string]string{
		"url":     baseURL,
		"ca_file": caPath,
		"org":     *org,
		"token":   *token,
	}
	infoBytes, _ := json.MarshalIndent(info, "", "  ")
	if err := os.WriteFile(filepath.Join(*outDir, "server.json"), infoBytes, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write server.json: %v\n", err)
		os.Exit(1)
	}

	fmt.Println(baseURL)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	<-sigCh

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}
