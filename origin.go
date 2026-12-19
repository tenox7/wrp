package main

// Brave Origin's licence in WRP's profile
//
// Brave Origin asks for its licence (chrome://brave-origin-startup) in a new
// profile, and WRP's profiles are new. The licence is in the Local State of
// the user's own Brave Origin profile, as plain JSON: "skus" (the order and
// its credentials) and brave.origin (purchase_validated, which Brave sets
// once it has checked them; with skus alone it still asks once). WRP copies
// both into its profile before the browser starts.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// WRP's own temp profile, which brStop removes
var brTmpDir string

func isOrigin(browser string) bool {
	return strings.Contains(strings.ToLower(filepath.Base(browser)), "origin")
}

// originLocalState: the Local State of the user's own Brave Origin profile
func originLocalState() string {
	h, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(h, "Library", "Application Support", "BraveSoftware", "Brave-Origin", "Local State")
	case "windows":
		return filepath.Join(os.Getenv("LOCALAPPDATA"), "BraveSoftware", "Brave-Origin", "User Data", "Local State")
	}
	return filepath.Join(h, ".config", "BraveSoftware", "Brave-Origin", "Local State")
}

// originLicence copies the licence into the profile dir, a new temp one
// when dir is "". It gives the profile to start with, "" when the user's
// Brave Origin has no licence to copy.
func originLicence(dir string) (string, error) {
	src := map[string]json.RawMessage{}
	b, err := os.ReadFile(originLocalState())
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(b, &src); err != nil {
		return "", err
	}
	var brave map[string]json.RawMessage
	json.Unmarshal(src["brave"], &brave)
	if src["skus"] == nil || brave["origin"] == nil {
		return "", nil
	}
	if dir == "" {
		if dir, err = os.MkdirTemp("", "wrp-brave-origin-"); err != nil {
			return "", err
		}
		brTmpDir = dir
	} else if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	ls := filepath.Join(dir, "Local State")
	dst := map[string]json.RawMessage{}
	if b, err := os.ReadFile(ls); err == nil {
		if err := json.Unmarshal(b, &dst); err != nil {
			return "", err
		}
	}
	if dst["skus"] != nil {
		return dir, nil // the profile has it already, and Brave keeps it up to date
	}
	var db map[string]json.RawMessage
	json.Unmarshal(dst["brave"], &db)
	if db == nil {
		db = map[string]json.RawMessage{}
	}
	db["origin"] = brave["origin"]
	dst["brave"], _ = json.Marshal(db)
	dst["skus"] = src["skus"]
	b, err = json.Marshal(dst)
	if err != nil {
		return "", err
	}
	return dir, os.WriteFile(ls, b, 0o600)
}
