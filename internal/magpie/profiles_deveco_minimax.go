package magpie

// These are packed-tree SHA-256s, not checkout or tarball hashes. The MIT
// magpie-community/plugins dist archives at a7731f06 matched index.json's
// SHA-512s and the packlists at 9d09d30 (0.1.11/0.2.29) and 0c614c11
// (0.1.10/0.2.28). The older pair differs only in version and opencode2.mjs,
// which neither Magpie entrypoint loads.
func devEcoProfile() managedProfile {
	const studio = "https://cn.devecostudio.huawei.com"
	const maas = studio + "/sse/codeGenie/maas/v2"
	return managedProfile{
		ID:        "deveco",
		Package:   "@magpie-community/opencode-deveco-auth",
		Providers: map[string]string{"deveco": "magpie-deveco"},
		Accounts:  true,
		Origins:   []string{studio},
		// packages/deveco/index.mjs: modelsOf reads only the account's
		// modelConfig. Test fixtures are not reviewed model IDs. Reserve
		// both chat paths against account RPCs without granting inference.
		Reserved: []string{
			maas + "/chat/completions",
			maas + "/no-stream/chat/completions",
		},
		Operations: []string{"catalog", "accounts", "models", "quota"},
		Releases: []reviewedTree{
			{Version: "0.1.11", Digest: "e9a35f85a26cc4e779e131513867de2a6ba5b6f50f9f7afae4f63eed70a33079"},
			{Version: "0.1.10", Digest: "c0cc1640b0a38f0660cb2aead04523cecbfe8908dff7e418bb0fc7757cb51938"},
		},
	}
}

func miniMaxProfile() managedProfile {
	const china = "https://agent.minimax.cn"
	const global = "https://agent.minimax.io"
	// packages/minimax/index.mjs: MODELS, VERIFIED_LIMITS and the recorded
	// testdata/models-cn-2026-12-15.json cover these Messages IDs. The host
	// still requires an account catalog match. No media, tools or in-request
	// writeback: the device flow rotates refresh tokens.
	messages := func(origin string) executionApproval {
		return executionApproval{
			Models: map[string]string{
				"DeepSeek-Flash":             "claude",
				"MiniMax-M2.7":               "claude",
				"MiniMax-M2.7-highspeed":     "claude",
				"MiniMax-M3":                 "claude",
				"MiniMax-M3.1-Flash":         "claude",
				"MiniMax-M3.1-Flash-Preview": "claude",
				"MiniMax-M4":                 "claude",
			},
			Targets: []string{origin + "/mavis/api/v1/llm/v1/messages"},
		}
	}
	cnOrigins := []string{"https://account.minimax.cn", china, "https://agent.minimaxi.com", "https://www.minimaxi.com"}
	globalOrigins := []string{"https://account.minimax.io", global, "https://platform.minimax.io"}
	return managedProfile{
		ID:      "minimax",
		Package: "@magpie-community/opencode-minimax-auth",
		Providers: map[string]string{
			"minimax-code":        "magpie-minimax-code",
			"minimax-code-global": "magpie-minimax-code-global",
		},
		Accounts:        true,
		Origins:         append(cnOrigins, globalOrigins...),
		ProviderOrigins: map[string][]string{"minimax-code": cnOrigins, "minimax-code-global": globalOrigins},
		Execution: map[string]executionApproval{
			"minimax-code":        messages(china),
			"minimax-code-global": messages(global),
		},
		Operations: []string{"catalog", "accounts", "models", "quota", "execution"},
		Releases: []reviewedTree{
			{Version: "0.2.29", Digest: "28b86576a44288db1b91112d5eec70be9bdac12af1041d72175a0f51cc9a8d4c"},
			{Version: "0.2.28", Digest: "57b6814c0b6c3c1a318f38cdcd6955769010f4ce3eebcc8eb55e6cb1cfedc984"},
		},
	}
}
