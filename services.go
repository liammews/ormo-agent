package main

import (
	"context"
	"sort"
	"strings"
)

type serviceSignature struct {
	canonical string
	category  string // "llm" | "agent" | "infra"
	patterns  []string
	checkCmd  bool
}

var knownServices = []serviceSignature{
	// Local LLM / inference runtimes
	{canonical: "llama-server", category: "llm", patterns: []string{"llama-server", "llama.cpp"}},
	{canonical: "ollama", category: "llm", patterns: []string{"ollama"}},
	{canonical: "vllm", category: "llm", patterns: []string{"vllm"}, checkCmd: true},
	{canonical: "sglang", category: "llm", patterns: []string{"sglang"}, checkCmd: true},
	{canonical: "mlx-lm", category: "llm", patterns: []string{"mlx_lm", "mlx-lm"}, checkCmd: true},
	{canonical: "lmstudio", category: "llm", patterns: []string{"lm studio", "lms"}},
	{canonical: "comfyui", category: "llm", patterns: []string{"comfyui"}, checkCmd: true},
	{canonical: "exo", category: "llm", patterns: []string{"exo"}, checkCmd: true},
	{canonical: "koboldcpp", category: "llm", patterns: []string{"koboldcpp"}},

	// Autonomous & coding AI agents
	{canonical: "openclaw", category: "agent", patterns: []string{"openclaw"}, checkCmd: true},
	{canonical: "grokbot", category: "agent", patterns: []string{"grokbot"}, checkCmd: true},
	{canonical: "claude", category: "agent", patterns: []string{"claude"}},
	{canonical: "codex", category: "agent", patterns: []string{"codex"}},
	{canonical: "opencode", category: "agent", patterns: []string{"opencode"}},
	{canonical: "aider", category: "agent", patterns: []string{"aider"}, checkCmd: true},
	{canonical: "goose", category: "agent", patterns: []string{"goose"}},
	{canonical: "agy", category: "agent", patterns: []string{"agy"}},
	{canonical: "t3code", category: "agent", patterns: []string{"t3code", "t3"}},
	{canonical: "n8n", category: "agent", patterns: []string{"n8n"}, checkCmd: true},

	// Host infrastructure
	{canonical: "tailscaled", category: "infra", patterns: []string{"tailscaled"}},
	{canonical: "dockerd", category: "infra", patterns: []string{"dockerd", "com.docker.backend"}},
	{canonical: "cloudflared", category: "infra", patterns: []string{"cloudflared"}},
	{canonical: "postgres", category: "infra", patterns: []string{"postgres"}},
	{canonical: "redis", category: "infra", patterns: []string{"redis-server"}},
	{canonical: "caddy", category: "infra", patterns: []string{"caddy"}},
	{canonical: "nginx", category: "infra", patterns: []string{"nginx"}},
}

func isInterpreterName(lower string) bool {
	return lower == "python" ||
		lower == "python3" ||
		strings.HasPrefix(lower, "python3.") ||
		lower == "node" ||
		lower == "bun" ||
		lower == "deno"
}

func matchServiceSignature(ctx context.Context, cand procCandidate) (string, string, bool) {
	// Windows names processes after their file, e.g. ollama.exe.
	lowerName := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(cand.sample.Name)), ".exe")
	if lowerName == "" || lowerName == "ormo-agent" {
		return "", "", false
	}

	for _, sig := range knownServices {
		for _, pat := range sig.patterns {
			if lowerName == pat || strings.HasPrefix(lowerName, pat+"-") || strings.HasPrefix(lowerName, pat+" ") {
				return sig.canonical, sig.category, true
			}
		}
	}

	// Only inspect cmdline on Python/Node/Bun interpreters using >= 32 MB RSS to avoid syscall overhead.
	if cand.sample.RSSBytes >= 32*1024*1024 && isInterpreterName(lowerName) {
		cmdline, err := cand.entry.proc.CmdlineWithContext(ctx)
		if err == nil && cmdline != "" {
			lowerCmd := strings.ToLower(cmdline)
			for _, sig := range knownServices {
				if !sig.checkCmd {
					continue
				}
				for _, pat := range sig.patterns {
					if strings.Contains(lowerCmd, pat) {
						return sig.canonical, sig.category, true
					}
				}
			}
		}
	}

	return "", "", false
}

func detectServices(ctx context.Context, candidates []procCandidate) []ServiceSample {
	agg := make(map[string]*ServiceSample)

	for _, cand := range candidates {
		canonical, category, ok := matchServiceSignature(ctx, cand)
		if !ok {
			continue
		}
		existing, found := agg[canonical]
		if !found {
			agg[canonical] = &ServiceSample{
				Name:      canonical,
				Category:  category,
				Instances: 1,
				CPUPct:    cand.sample.CPUPct,
				RSSBytes:  cand.sample.RSSBytes,
			}
		} else {
			existing.Instances++
			existing.CPUPct = round2(existing.CPUPct + cand.sample.CPUPct)
			existing.RSSBytes += cand.sample.RSSBytes
		}
	}

	out := make([]ServiceSample, 0, len(agg))
	for _, svc := range agg {
		out = append(out, *svc)
	}

	catOrder := map[string]int{"llm": 0, "agent": 1, "infra": 2}
	sort.Slice(out, func(i, j int) bool {
		if catOrder[out[i].Category] != catOrder[out[j].Category] {
			return catOrder[out[i].Category] < catOrder[out[j].Category]
		}
		return out[i].RSSBytes > out[j].RSSBytes
	})

	if len(out) > 20 {
		out = out[:20]
	}
	return out
}
