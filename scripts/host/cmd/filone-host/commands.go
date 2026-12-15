// Code generated from the packages under scripts/host/internal/commands. DO NOT EDIT.

package main

import (
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/backuppostgres"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/bootstrapprod"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/bootstrapstaging"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/createestatebuckets"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/deployapps"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/deployimport"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/deployplatform"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/deployrag"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/importca"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/importfirewall"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/installtools"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/keygen"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/libhelper"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/onboardingrequest"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/pdpgate"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/provisionapps"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/reconcile"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/reloadstaginghostcaddy"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/reportimportcerts"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/reportpoolhealth"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/resetapps"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/setupvpn"
	"github.com/fil-forge/infra-nodes/scripts/host/internal/commands/storehiltproof"

	"github.com/fil-forge/infra-nodes/scripts/host/internal/sys"
)

var commands = map[string]func(*sys.Host, []string){
	backuppostgres.Name:         backuppostgres.Main,
	bootstrapprod.Name:          bootstrapprod.Main,
	bootstrapstaging.Name:       bootstrapstaging.Main,
	createestatebuckets.Name:    createestatebuckets.Main,
	deployapps.Name:             deployapps.Main,
	deployimport.Name:           deployimport.Main,
	deployplatform.Name:         deployplatform.Main,
	deployrag.Name:              deployrag.Main,
	importca.Name:               importca.Main,
	importfirewall.Name:         importfirewall.Main,
	installtools.Name:           installtools.Main,
	keygen.Name:                 keygen.Main,
	libhelper.Name:              libhelper.Main,
	onboardingrequest.Name:      onboardingrequest.Main,
	pdpgate.Name:                pdpgate.Main,
	provisionapps.Name:          provisionapps.Main,
	reconcile.Name:              reconcile.Main,
	reloadstaginghostcaddy.Name: reloadstaginghostcaddy.Main,
	reportimportcerts.Name:      reportimportcerts.Main,
	reportpoolhealth.Name:       reportpoolhealth.Main,
	resetapps.Name:              resetapps.Main,
	setupvpn.Name:               setupvpn.Main,
	storehiltproof.Name:         storehiltproof.Main,
}
