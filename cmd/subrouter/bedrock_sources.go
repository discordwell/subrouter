package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/discordwell/subrouter/internal/proxy"
)

// openBedrock makes the Bedrock gateway, when it is on.
func (w *worker) openBedrock() error {
	if *w.bedrockEnable {
		token := strings.TrimSpace(*w.bedrockGatewayToken)
		if token == "" {
			token = strings.TrimSpace(os.Getenv("SUBROUTER_BEDROCK_GATEWAY_TOKEN"))
		}
		regions := parseBedrockRegions(*w.bedrockRegion)
		if len(regions) == 0 {
			return errors.New("bedrock: no AWS regions configured")
		}
		profileNames := bedrockAWSProfileNames(*w.bedrockProfiles)
		awsCfg, sources, err := loadBedrockAWSSources(context.Background(), regions[0], profileNames, *w.bedrockAutoBump)
		if err != nil {
			return fmt.Errorf("bedrock: load AWS config: %w", err)
		}
		if len(sources) == 0 {
			return errors.New("bedrock: no AWS credentials available")
		}
		w.bedrockConfig = &proxy.BedrockConfig{
			Regions:      regions,
			Sources:      sources,
			GatewayToken: token,
			Transport:    w.outboundTransport,
			CostLogPath:  filepath.Join(filepath.Dir(*w.sessionPath), "bedrock-cost.jsonl"),
		}
		if *w.bedrockAutoBump {
			w.bedrockConfig.Bumper = proxy.NewBedrockQuotaBumper(awsCfg, slog.Default())
		}
		slog.Info("bedrock gateway enabled", "regions", strings.Join(regions, ","), "auth", token != "", "autobump", *w.bedrockAutoBump, "profiles", strings.Join(bedrockSourceNames(sources), ","))
	}
	return nil
}

func loadBedrockAWSSources(ctx context.Context, region string, profiles []string, autobump bool) (aws.Config, []proxy.BedrockCredentialSource, error) {
	if len(profiles) == 0 {
		cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
		if err != nil {
			return aws.Config{}, nil, err
		}
		if cfg.Credentials == nil {
			return cfg, nil, nil
		}
		source := proxy.BedrockCredentialSource{
			Name:        "default",
			Credentials: aws.NewCredentialsCache(cfg.Credentials),
		}
		if autobump {
			source.Bumper = proxy.NewBedrockQuotaBumper(cfg, slog.Default())
		}
		return cfg, []proxy.BedrockCredentialSource{source}, nil
	}

	var first aws.Config
	sources := make([]proxy.BedrockCredentialSource, 0, len(profiles))
	for _, profile := range profiles {
		cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region), awsconfig.WithSharedConfigProfile(profile))
		if err != nil {
			return aws.Config{}, nil, fmt.Errorf("profile %s: %w", profile, err)
		}
		if first.Region == "" {
			first = cfg
		}
		if cfg.Credentials == nil {
			return aws.Config{}, nil, fmt.Errorf("profile %s: no AWS credentials available", profile)
		}
		source := proxy.BedrockCredentialSource{
			Name:        profile,
			Credentials: aws.NewCredentialsCache(cfg.Credentials),
		}
		if autobump {
			source.Bumper = proxy.NewBedrockQuotaBumper(cfg, slog.Default())
		}
		sources = append(sources, source)
	}
	return first, sources, nil
}

func bedrockSourceNames(sources []proxy.BedrockCredentialSource) []string {
	names := make([]string, 0, len(sources))
	for _, source := range sources {
		names = append(names, source.Name)
	}
	return names
}

func bedrockAWSProfileNames(flagValue string) []string {
	if profiles := splitProfileList(flagValue); len(profiles) > 0 {
		return profiles
	}
	if profiles := splitProfileList(os.Getenv("SUBROUTER_BEDROCK_PROFILES")); len(profiles) > 0 {
		return profiles
	}
	return discoverBedrockAWSProfiles(awsSharedConfigPaths())
}

func parseBedrockRegions(raw string) []string {
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		region := strings.TrimSpace(part)
		if region == "" || seen[region] {
			continue
		}
		seen[region] = true
		out = append(out, region)
	}
	return out
}

func splitProfileList(raw string) []string {
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\n' || r == '\t'
	}) {
		name := strings.TrimSpace(part)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func awsSharedConfigPaths() []string {
	var paths []string
	if path := strings.TrimSpace(os.Getenv("AWS_CONFIG_FILE")); path != "" {
		paths = append(paths, path)
	}
	if path := strings.TrimSpace(os.Getenv("AWS_SHARED_CREDENTIALS_FILE")); path != "" {
		paths = append(paths, path)
	}
	if len(paths) > 0 {
		return paths
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	return []string{
		filepath.Join(home, ".aws", "config"),
		filepath.Join(home, ".aws", "credentials"),
	}
}

func discoverBedrockAWSProfiles(paths []string) []string {
	seen := map[string]bool{}
	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			name, ok := awsProfileSectionName(scanner.Text())
			if ok && isBedrockAWSProfileName(name) {
				seen[name] = true
			}
		}
		_ = file.Close()
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Slice(out, func(i, j int) bool {
		ai, aok := numericAWSProfileSuffix(out[i])
		aj, jok := numericAWSProfileSuffix(out[j])
		if aok && jok {
			return ai < aj
		}
		if aok != jok {
			return aok
		}
		return out[i] < out[j]
	})
	return out
}

func awsProfileSectionName(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "[") || !strings.HasSuffix(trimmed, "]") {
		return "", false
	}
	name := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(trimmed, "["), "]"))
	name = strings.TrimPrefix(name, "profile ")
	name = strings.TrimSpace(name)
	return name, name != ""
}

func isBedrockAWSProfileName(name string) bool {
	_, ok := numericAWSProfileSuffix(name)
	return ok
}

func numericAWSProfileSuffix(name string) (int, bool) {
	if !strings.HasPrefix(name, "aw") || len(name) == 2 {
		return 0, false
	}
	n, err := strconv.Atoi(name[2:])
	return n, err == nil
}
