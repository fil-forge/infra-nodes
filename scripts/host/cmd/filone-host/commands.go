// Code generated from the packages under scripts/host/internal/commands. DO NOT EDIT.

package main

import (
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/backuppostgres"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/bootstrapprod"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/bootstrapstaging"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/deployapps"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/deployplatform"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/deployrag"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/importfirewall"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/reconcile"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/reloadstaginghostcaddy"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/reportpoolhealth"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/setupvpn"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

var commands = map[string]func(*sys.Host, []string){
	backuppostgres.Name:         backuppostgres.Main,
	bootstrapprod.Name:          bootstrapprod.Main,
	bootstrapstaging.Name:       bootstrapstaging.Main,
	deployapps.Name:             deployapps.Main,
	deployplatform.Name:         deployplatform.Main,
	deployrag.Name:              deployrag.Main,
	importfirewall.Name:         importfirewall.Main,
	reconcile.Name:              reconcile.Main,
	reloadstaginghostcaddy.Name: reloadstaginghostcaddy.Main,
	reportpoolhealth.Name:       reportpoolhealth.Main,
	setupvpn.Name:               setupvpn.Main,
}
