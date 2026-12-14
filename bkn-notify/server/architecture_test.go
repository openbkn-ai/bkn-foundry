// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package main

import (
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"
)

const module = "github.com/openbkn-ai/bkn-foundry/bkn-notify/server"

// layer is the part of the module a package belongs to.
func layer(pkg string) string {
	rel := strings.TrimPrefix(strings.TrimPrefix(pkg, module), "/")
	switch {
	case rel == "":
		return "main"
	case strings.HasPrefix(rel, "domain/entity"):
		return "entity"
	case strings.HasPrefix(rel, "domain/service"):
		return "service"
	case strings.HasPrefix(rel, "port/"):
		return "port"
	case strings.HasPrefix(rel, "driveradapter/"):
		return "driveradapter"
	case strings.HasPrefix(rel, "drivenadapter/"):
		return "drivenadapter"
	case strings.HasPrefix(rel, "boot"):
		return "boot"
	}
	return "unknown"
}

// allowed says which packages of the module a package may import. Outside
// the module, only domain/entity is restricted, to the standard library.
func allowed(from, to string) bool {
	rel := strings.TrimPrefix(strings.TrimPrefix(to, module), "/")
	switch layer(from) {
	case "entity":
		return layer(to) == "entity"
	case "port":
		return layer(to) == "entity" || layer(to) == "port"
	case "service":
		return layer(to) == "entity" || layer(to) == "port"
	case "driveradapter":
		return layer(to) == "entity" || rel == "port/driver" || layer(to) == "driveradapter"
	case "drivenadapter":
		return layer(to) == "entity" || rel == "port/driven" || from == to
	case "boot":
		return layer(to) != "main"
	case "main":
		return layer(to) == "boot"
	}
	return false
}

// TestLayering reads every package's imports with go list and fails on an
// import against the direction of the hexagonal layout. It cannot see every
// shortcut, such as a type copied across layers; review still has to.
func TestLayering(t *testing.T) {
	out, err := exec.Command("go", "list", "-json", module+"/...").Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("go list: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("go list: %v", err)
	}
	decoder := json.NewDecoder(strings.NewReader(string(out)))
	checked := 0
	for {
		var pkg struct {
			ImportPath string
			Imports    []string
			Standard   bool
		}
		if err := decoder.Decode(&pkg); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		checked++
		if layer(pkg.ImportPath) == "unknown" {
			t.Errorf("%s is in no layer; place it under domain, port, driveradapter, drivenadapter or boot", pkg.ImportPath)
			continue
		}
		for _, imp := range pkg.Imports {
			inModule := strings.HasPrefix(imp, module+"/")
			if !inModule {
				if layer(pkg.ImportPath) == "entity" && strings.Contains(strings.SplitN(imp, "/", 2)[0], ".") {
					t.Errorf("%s imports %s: domain/entity uses only the standard library", pkg.ImportPath, imp)
				}
				continue
			}
			if !allowed(pkg.ImportPath, imp) {
				t.Errorf("%s (%s) must not import %s (%s)", pkg.ImportPath, layer(pkg.ImportPath), imp, layer(imp))
			}
		}
	}
	if checked < 8 {
		t.Fatalf("go list returned only %d packages", checked)
	}
}

func TestLayeringRules(t *testing.T) {
	cases := []struct {
		from, to string
		ok       bool
	}{
		{"domain/service", "drivenadapter/mariadb", false},
		{"domain/entity", "port/driven", false},
		{"driveradapter/api", "domain/service", false},
		{"driveradapter/api", "port/driven", false},
		{"driveradapter/api", "driveradapter/metrics", true},
		{"drivenadapter/mariadb", "port/driver", false},
		{"drivenadapter/mariadb", "drivenadapter/token", false},
		{"drivenadapter/mariadb", "port/driven", true},
		{"boot", "drivenadapter/mariadb", true},
		{"", "domain/service", false},
	}
	for _, tc := range cases {
		from, to := strings.TrimSuffix(module+"/"+tc.from, "/"), module+"/"+tc.to
		if got := allowed(from, to); got != tc.ok {
			t.Errorf("%s -> %s: allowed %v, want %v", tc.from, tc.to, got, tc.ok)
		}
	}
}
