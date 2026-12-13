# Codex base instructions

The base instructions come from the OpenAI Codex repository at commit
`646f7c0a91b8e327d263335da68ae8ef212895ce` and are distributed under the
Apache License 2.0 in this directory.

- `gpt-5-codex.md` and `gpt-5.1.md` come from `codex-rs/core`.
- The remaining model-specific files are the bundled `model_messages.instructions_template`
  values from `codex-rs/models-manager/models.json`.

`persistent.md` and `persistent_turn_budget.json` contain the GPT-6.3 Astra
`model_messages.persistent_instructions` and `model_messages.persistent_turn_budget`
values from the [Codex 0.177.3 catalog](https://github.com/openai/codex/blob/rust-v0.177.3/codex-rs/models-manager/models.json)
under the same license. They match CLIProxyAPI v8.1.23. Refresh these alongside
the mode declarations in `proxy_codex_models.go`.

Keep the model selection in `codex_instructions.go` synchronized when these
assets are refreshed.
