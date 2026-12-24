// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package lens holds the files every Lens binary carries with it: the
// dashboard's static assets and templates, the IAB content taxonomy, the
// IANA TLD list, and the deploy files a box is installed and updated with.
// Embedding them means a deployed binary can never run against a taxonomy, a
// main.js or an update script from a different release.
package lens

import "embed"

// Static is the dashboard's static tree (served under /static).
//
//go:embed all:static
var Static embed.FS

// Templates holds the dashboard's HTML templates.
//
//go:embed templates
var Templates embed.FS

// ContentTaxonomy is the IAB content taxonomy (TSV) the classifier may use.
//
//go:embed content_taxonomy.tsv
var ContentTaxonomy []byte

// IANATLDs is the IANA root-zone TLD list used by input detection.
//
//go:embed iana_tlds.txt
var IANATLDs []byte

// DeployFiles is what a production box needs beside the binary: the systemd
// unit, proxy configs, motd and layout marker (deploy/), and the operator
// scripts with the cosign pin they verify releases against (scripts/). A box
// has no source checkout, so `lens extract-deploy` (internal/deployfiles)
// writes them out of the signed binary. The scripts only CI runs
// (scripts/version.sh and the like) are not here.
//
//go:embed deploy scripts/bootstrap.sh scripts/update.sh scripts/rollback.sh scripts/host.sh scripts/cosign.lock scripts/lib
var DeployFiles embed.FS
