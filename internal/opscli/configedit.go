// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package opscli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ElcanoTek/lens/internal/config"
)

// config is `lens config [edit]`.
func (c *CLI) config(args []string) int {
	if len(args) != 1 || args[0] != "edit" {
		fmt.Fprintln(c.Stderr, "usage: lens config edit")
		return 2
	}
	if !c.newLayout() {
		// On a box without release folders config.json is the service's
		// file, which root does not write.
		fmt.Fprintf(c.Stderr, "lens config edit needs release folders, which %s does not have yet; "+
			"edit %s as %s instead\n", c.appDir(), c.configFile(), c.serviceUser())
		return 1
	}
	if c.Geteuid() != 0 {
		return c.reexecAsRoot("config", args)
	}
	return c.configEditRoot()
}

func (c *CLI) configFile() string { return filepath.Join(c.appDir(), "config.json") }

// configEditRoot is `lens config edit` on the new layout (R9), as
// envEditRoot is for .env: config.json is root's (root:lens 0640), so the
// editor works on a copy in root's private deploy directory, and only a copy
// that is a JSON object is written back, the one way root writes
// configuration (writeRootConfig). A missing config.json starts from the
// built-in defaults. An editor that fails, or a result that does not parse,
// leaves config.json as it was.
func (c *CLI) configEditRoot() int {
	path := c.configFile()
	fail := func(err error) int {
		fmt.Fprintf(c.Stderr, "lens config edit: %v\n", err)
		return 1
	}
	current, err := readConfig(path, true)
	if err != nil {
		return fail(err)
	}
	if current == nil {
		var defaults bytes.Buffer
		if err := config.Default().WriteJSON(&defaults); err != nil {
			return fail(err)
		}
		current = defaults.Bytes()
	}
	gid, err := c.serviceGID()
	if err != nil {
		return fail(err)
	}
	tmp, err := c.deployTmpFile("config-edit-*.json")
	if err != nil {
		return fail(err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(current)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fail(err)
	}
	editor := firstNonEmpty(c.Getenv("EDITOR"), "vi")
	if status := c.Run(context.Background(), append(strings.Fields(editor), tmp.Name())); status != 0 {
		fmt.Fprintf(c.Stderr, "lens config edit: the editor exited %d; %s left unchanged\n", status, path)
		return status
	}
	edited, err := readConfig(tmp.Name(), false)
	if err != nil {
		return fail(err)
	}
	var object map[string]any
	if err := json.Unmarshal(edited, &object); err != nil || object == nil {
		if err == nil {
			err = fmt.Errorf("not a JSON object")
		}
		fmt.Fprintf(c.Stderr, "lens config edit: the edited file is not a JSON object (%v); %s left unchanged\n", err, path)
		return 1
	}
	if err := c.writeRootConfig(path, edited, gid); err != nil {
		return fail(err)
	}
	fmt.Fprintln(c.Stdout, "config.json saved; apply it with: lens restart")
	return 0
}
