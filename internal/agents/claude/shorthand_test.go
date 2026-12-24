package claude

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// What tests call by a shorter name than the program does.

func VerifyAccessToken(ctx context.Context, client *http.Client, accessToken string) error {
	_, err := VerifyAccessTokenIdentity(ctx, client, accessToken)
	return err
}

// ObservedFeatureUsageWindows reads model-scoped quota from a real Claude
// response. Account-wide windows are available from ObservedUsageWindows so
// the controller can schedule the next check from the provider reset.
func ObservedFeatureUsageWindows(header http.Header, now time.Time) []accounts.UsageWindow {
	var observed []accounts.UsageWindow
	for _, window := range ObservedUsageWindows(header, now) {
		if window.Feature != "" {
			observed = append(observed, window)
		}
	}
	return observed
}

// FetchOrganizationUUID is FetchResetProfile's organization alone.
func FetchOrganizationUUID(ctx context.Context, client *http.Client, accessToken string) (string, error) {
	profile, err := FetchResetProfile(ctx, client, accessToken)
	return profile.OrganizationUUID, err
}

func stageProfileInstancePaths(paths []string) ([]stagedProfileInstance, error) {
	credentialSetVersion, err := filesystemProfileCredentialVersion(paths)
	if err != nil {
		return nil, err
	}
	return stageProfileInstancePathsWithVersion(paths, credentialSetVersion, syncProfileRemovalParents)
}

func stageProfileInstancePathsWithSync(
	paths []string,
	syncParents func(map[string]struct{}) error,
) ([]stagedProfileInstance, error) {
	credentialSetVersion, err := filesystemProfileCredentialVersion(paths)
	if err != nil {
		return nil, err
	}
	return stageProfileInstancePathsWithVersion(paths, credentialSetVersion, syncParents)
}

func rollbackStagedProfileInstances(staged []stagedProfileInstance) error {
	return rollbackStagedProfileInstancesWithSync(staged, syncProfileRemovalParents)
}

func deleteStagedProfileInstances(
	staged []stagedProfileInstance,
) error {
	return deleteStagedProfileInstancesWithSync(staged, syncProfileRemovalParents)
}

func deleteOrphanedStagedProfileInstances(instancePaths []string) error {
	return deleteOrphanedStagedProfileInstancesWithSync(instancePaths, syncProfileRemovalParents)
}

func filesystemProfileCredentialVersion(instancePaths []string) (string, error) {
	entries := make([]profileCredentialVersionEntry, 0, len(instancePaths))
	for _, instancePath := range instancePaths {
		entry := profileCredentialVersionEntry{originalPath: instancePath}
		info, err := os.Lstat(instancePath)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return "", fmt.Errorf("Claude profile instance %q is not a regular directory", instancePath)
			}
			entry.instancePresent = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		payload, err := os.ReadFile(filepath.Join(instancePath, ".credentials.json"))
		if err == nil {
			entry.payloadPresent = true
			entry.payload = payload
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		entries = append(entries, entry)
	}
	return profileCredentialEntriesVersion(entries)
}

func cleanupExactStagedProfileCredentialLocked(instancePaths []string, expectedVersion string) error {
	return cleanupExactStagedProfileCredentialLockedWithSync(instancePaths, expectedVersion, syncProfileRemovalParents)
}

// CredentialRefreshState returns one current credential snapshot and whether
// status should enter the account-disk publication transaction to refresh it.
// The refresh path rechecks this state under its per-profile refresh lock, so a
// concurrent rotation between this preflight and refresh remains harmless.
func (s Store) CredentialRefreshState(ctx context.Context, profile Profile, now time.Time) (accounts.Account, *CredentialInfo, bool, error) {
	configDir := s.ClaudeConfigDir(profile.Name)
	current, ok := s.FindProfile(profile.Name)
	if !ok || profileInstancePathKey(s.ClaudeConfigDir(current.Name)) != profileInstancePathKey(configDir) {
		return accounts.Account{}, nil, false, fmt.Errorf("Claude profile %q is no longer current", profile.Name)
	}
	credential, err := s.ReadCredential(ctx, configDir)
	if err != nil {
		return accounts.Account{}, nil, false, err
	}
	if credential == nil || credential.AccessToken == "" {
		return accounts.Account{}, credential, false, noAccessTokenError(profile.Name, credential)
	}
	if err := longLivedCredentialError(profile.Name, credential, now); err != nil {
		return accounts.Account{}, credential, false, err
	}
	account, ok := profileAccount(current, configDir, credential)
	if !ok {
		return accounts.Account{}, credential, false, fmt.Errorf("Claude profile %q has no usable credential", profile.Name)
	}
	needsRefresh := credential.RefreshToken != "" && credentialExpiredAt(credential, 60*time.Second, now)
	return account, credential, needsRefresh, nil
}
