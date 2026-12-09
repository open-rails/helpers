package apicontract

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Files renders the checked-in contract artifacts keyed by repository path.
func (c *Contract) Files() map[string][]byte {
	openapi, version := c.OpenAPI()
	return map[string][]byte{
		c.cfg.OpenAPIPath:    openapi,
		c.cfg.TypeScriptPath: c.TypeScript(version),
	}
}

// Stale lists artifacts under dir that differ from files.
func Stale(dir string, files map[string][]byte) []string {
	var stale []string
	for _, path := range sortedKeys(files) {
		current, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil || !bytes.Equal(current, files[path]) {
			stale = append(stale, path)
		}
	}
	return stale
}

// Write replaces the artifacts under dir.
func Write(dir string, files map[string][]byte) error {
	for _, path := range sortedKeys(files) {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(full, files[path], 0o644); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
	}
	return nil
}

// RunCLI executes the standard apicontract CLI (-check, -dir) for cfg.
func RunCLI(cfg Config, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("apicontract", flag.ContinueOnError)
	if stderr != nil {
		fs.SetOutput(stderr)
	}
	check := fs.Bool("check", false, "fail if checked-in artifacts differ from the source")
	dir := fs.String("dir", ".", "repository root")
	if err := fs.Parse(args); err != nil {
		return err
	}

	contract, err := Generate(*dir, cfg)
	if err != nil {
		return err
	}
	files := contract.Files()
	if *check {
		if stale := Stale(*dir, files); len(stale) > 0 {
			return fmt.Errorf("API contract artifacts are stale: %s\nrun: %s", strings.Join(stale, ", "), contract.cfg.GenerateCommand)
		}
		return nil
	}
	return Write(*dir, files)
}

// Main runs RunCLI with os.Args[1:] and exits non-zero on error.
func Main(cfg Config) {
	if err := RunCLI(cfg, os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
