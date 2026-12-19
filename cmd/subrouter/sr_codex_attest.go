package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/proxy"
)

const codexAttestLegacyCommand = "sr codex attest-legacy"

func isCodexAttestLegacyCommand(args []string) bool {
	return len(args) > 1 && args[0] == "codex" && args[1] == "attest-legacy"
}

// attestLegacyCodexCredentials repairs stored Codex OAuth records that predate
// provenance tracking. Each one is refreshed once so the provider rotates its
// refresh token, then recorded as server-attested, which the serving isolation
// gate accepts. No interactive login is required. Records whose refresh token
// is also the interactive login on this machine are reported and skipped.
func (r srRunner) attestLegacyCodexCredentials(ctx context.Context, args []string) error {
	command := codexCommandFor(r.programOrSubrouter(), codexAttestLegacyCommand)
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(r.errOut)
	stateDir := flags.String("state-dir", "", "attest the store under this service state root instead of the local store")
	dryRun := flags.Bool("dry-run", false, "list the records that would be attested without refreshing anything")
	var only stringList
	flags.Var(&only, "only", "attest one stored Codex OAuth identity (repeatable)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("usage: %s [--state-dir PATH] [--dry-run] [--only ACCOUNT]...", command)
	}

	store := r.store
	if strings.TrimSpace(*stateDir) != "" {
		root, err := normalizeStateRoot(*stateDir)
		if err != nil {
			return err
		}
		store = rawCodexStoreForStateRoot(root)
	}

	targets, err := codexIsolationTargets(store)
	if err != nil {
		return err
	}
	targets, err = selectCodexAttestTargets(targets, only)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		fmt.Fprintln(r.out, "All stored Codex OAuth accounts are isolated. Nothing to attest.")
		return nil
	}
	if *dryRun {
		r.printAttestLegacyDryRun(targets)
		return nil
	}

	fmt.Fprintf(r.out, "Attesting %d stored Codex OAuth account(s) in %s.\n", len(targets), store.Dir)
	attested, skipped, failed := 0, 0, 0
	for _, target := range targets {
		err := proxy.PublishAccountDiskMutation(ctx, store.StoreDir(), func() (bool, error) {
			_, attestErr := store.AttestStoredLegacyOAuth(ctx, r.client, target.Email)
			return attestErr == nil, attestErr
		})
		err = target.storeError(err)
		switch {
		case err == nil:
			attested++
			fmt.Fprintf(r.out, "  attested %s\n", target.name)
		case attestLegacySkips(err):
			skipped++
			fmt.Fprintf(r.out, "  skipped  %s\n", r.attestLegacySkipLine(target, err))
		default:
			failed++
			fmt.Fprintf(r.out, "  failed   %s: %v\n", target.name, err)
		}
	}
	fmt.Fprintf(r.out, "\nAttested %d, skipped %d, failed %d.\n", attested, skipped, failed)
	if failed != 0 {
		return fmt.Errorf("%d stored Codex OAuth account(s) could not be attested", failed)
	}
	return nil
}

// printAttestLegacyDryRun sorts targets as the run will treat them
// (accounts.CheckAttestLegacy): the records it would attest, those it would
// skip with the run's reason, and those it cannot attest without trying
// (PATCHES §136). The dry run listed every target as one it would attest.
// A heading with no record is left out.
func (r srRunner) printAttestLegacyDryRun(targets []codexNotServing) {
	var attest []codexNotServing
	var skip, fail []string
	for _, target := range targets {
		switch err := target.storeError(accounts.CheckAttestLegacy(target.StoredCodexAccount)); {
		case err == nil:
			attest = append(attest, target)
		case attestLegacySkips(err):
			skip = append(skip, r.attestLegacySkipLine(target, err))
		default:
			fail = append(fail, fmt.Sprintf("%s: %v", target.name, err))
		}
	}
	if len(attest) > 0 {
		fmt.Fprintf(r.out, "%d stored Codex OAuth account(s) would be attested:\n", len(attest))
		printCodexTargetReasons(r.out, attest)
	}
	for _, group := range []struct {
		lines []string
		what  string
	}{{skip, "would be skipped"}, {fail, "would fail"}} {
		if len(group.lines) == 0 {
			continue
		}
		fmt.Fprintf(r.out, "%d stored Codex OAuth account(s) %s:\n", len(group.lines), group.what)
		for _, line := range group.lines {
			fmt.Fprintln(r.out, "  "+line)
		}
	}
}

// attestLegacySkips is an attestation answer that leaves a record as it is
// on purpose, which the run counts as skipped.
func attestLegacySkips(err error) bool {
	return errors.Is(err, accounts.ErrCodexCredentialAlreadyIsolated) || errors.Is(err, accounts.ErrCodexCredentialSharesActiveAuth)
}

// attestLegacySkipLine names a skipped record and why.
func (r srRunner) attestLegacySkipLine(target codexNotServing, err error) string {
	if !errors.Is(err, accounts.ErrCodexCredentialSharesActiveAuth) {
		return target.name + ": already isolated"
	}
	// Attesting would rotate the chain ~/.codex holds and sign that login
	// out; an isolated login gives the pool its own.
	shared := target
	shared.refusal = accounts.CodexRefusalSharesPersonalLogin
	return fmt.Sprintf("%s: %s. Give the pool its own login: %s",
		shared.name, codexNotServingReason(shared), codexAddCommand(r.programOrSubrouter(), shared.pinEmail()))
}

func selectCodexAttestTargets(targets []codexNotServing, only stringList) ([]codexNotServing, error) {
	if len(only) == 0 {
		return targets, nil
	}
	records := make([]accounts.StoredCodexAccount, len(targets))
	for i, target := range targets {
		records[i] = target.StoredCodexAccount
	}
	indexes, err := selectCodexRecordsByName(records, only, "not a stored Codex OAuth identity that needs attestation")
	if err != nil {
		return nil, err
	}
	selected := make([]codexNotServing, len(indexes))
	for i, index := range indexes {
		selected[i] = targets[index]
	}
	return selected, nil
}
