package magpie

// magpie-community/plugins dist a7731f06: verified index SHA-512 and compared
// every packed file with main 72295d4d (rollback: 1e19dd2c). Digests cover
// the unpacked package trees only. Both pairs differ only in package version
// and the OpenCode 2 adapter; the host loads opencode.mjs, not opencode2.mjs.
func zenFreeProfile() managedProfile {
	return managedProfile{
		ID:        "zen-free",
		Package:   "@magpie-community/opencode-zen-free-auth",
		Providers: map[string]string{"opencode-zen-free": "magpie-zen-free"},
		Accounts:  true,
		Origins:   []string{"https://opencode.ai", "https://models.opencode.ai", "https://raw.githubusercontent.com"},
		Execution: map[string]executionApproval{
			"opencode-zen-free": {
				// models.mjs: bootstrapProvider intersected with bootstrapProtocols.
				// No SystemOne or other protocols inferred from the live catalog.
				Models: map[string]string{
					"big-pickle":                  "openai",
					"deepseek-v4.1-flash-free":    "openai",
					"flint-40b-free":              "openai",
					"hy4-flash-free":              "openai",
					"iceman-free":                 "openai",
					"mimo-v2.6-flash-free":        "openai",
					"nemotron-3.5-lightning-free": "openai",
					"nemotron-3.5-super-vl-free":  "openai",
					"seaglass-alpha-free":         "openai",
				},
				// provider.mjs routes Chat separately from the discovery base.
				Targets: []string{"https://opencode.ai/inference/openai/v1/chat/completions"},
				Controls: []string{
					"https://opencode.ai/inference/v1/models",
					"https://models.opencode.ai/api.json",
					"https://raw.githubusercontent.com/anomalyco/opencode/dev/services/site/src/docs/content/console/models.mdx",
				},
			},
		},
		// auth.usage reports the plan only, not a remaining allowance.
		Operations: []string{"catalog", "accounts", "models", "quota", "execution"},
		Releases: []reviewedTree{
			{Version: "0.1.42", Digest: "0f3f913d984505e9614cc02da145851f2d07c60e8823cc0bb0f9d8e9426f0020"},
			{Version: "0.1.41", Digest: "abaaff0328f80735d42123b54de3c0e06a4b62b09c5290c0bd50b26ce61a2ff9"},
		},
	}
}

func loomyProfile() managedProfile {
	return managedProfile{
		ID:        "loomy",
		Package:   "@magpie-community/opencode-loomy-auth",
		Providers: map[string]string{"loomy": "magpie-loomy"},
		Accounts:  true,
		// SMS login and the models/points gateway, not the web check-in site.
		Origins: []string{"https://account.xfinfr.com", "https://loomyad.xunfei.cn"},
		Execution: map[string]executionApproval{
			"loomy": {
				// index.mjs STATIC_MODELS: Chat only, including Loomy's auto router.
				Models: map[string]string{
					"DeepSeek-V4.1-Flash":    "openai",
					"deepseek-v4-flash-0731": "openai",
					"MiniMax-M3":             "openai",
					"Kimi-k2.6":              "openai",
					"qwen-3.8-max":           "openai",
					"GLM-5.3-Flash":          "openai",
					"qwen3.8-flash":          "openai",
					"spark-x":                "openai",
					"mimo-v2.5":              "openai",
					"auto":                   "openai",
				},
				Targets: []string{"https://loomyad.xunfei.cn/api/v1/chat/completions"},
			},
		},
		Operations: []string{"catalog", "accounts", "models", "quota", "execution"},
		Releases: []reviewedTree{
			{Version: "0.1.27", Digest: "7f83a2fe2145bb56713b18dd0b3dec44402607bb86c48ba35a9e3a670e0ca20b"},
			{Version: "0.1.26", Digest: "77a8c4220bd9295cf2e91e5a07c67b8b9d4d939b4917d22f69b2f721cc0a23c8"},
		},
	}
}
