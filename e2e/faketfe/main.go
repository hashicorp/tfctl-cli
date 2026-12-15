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
	infoBytes, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to marshal server.json: %v\n", err)
		os.Exit(1)
	}

	// Print baseURL before publishing server.json so callers waiting on
	// server.json never observe an empty redirected stdout file.
	fmt.Println(baseURL)

	if err := writeFileAtomic(filepath.Join(*outDir, "server.json"), infoBytes, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write server.json: %v\n", err)
		os.Exit(1)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	<-sigCh

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
	}
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".server-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = os.Remove(tmpPath)
	}

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return err
	}
	return nil
}
