const test = require('node:test');
const assert = require('node:assert/strict');
const { spawnSync } = require('node:child_process');
const { existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, symlinkSync, writeFileSync } = require('node:fs');
const { tmpdir } = require('node:os');
const { basename, dirname, join } = require('node:path');
const { buildClientConfigSnippets } = require('./tokens.js');

const specialOrigin = 'https://gateway.example/"\\\t\n\x7f';
const specialToken = "sk-'\"\\\n$HOME `printf unsafe` $(printf unsafe)";

function findTomlPython() {
  // Python's standard TOML parser avoids adding a frontend runtime dependency.
  for (const command of ['python3', 'python3.14', 'python3.13', 'python3.12', 'python3.11']) {
    const result = spawnSync(command, ['-c', 'import sys, tomllib; print(sys.executable)'], {
      encoding: 'utf8'
    });
    if (result.error?.code === 'ENOENT' || result.stderr?.includes("No module named 'tomllib'")) continue;
    assert.equal(result.status, 0, result.stderr);
    return result.stdout.trimEnd();
  }
  assert.fail('Python 3.11+ is required to parse the generated TOML');
}

const python = findTomlPython();

function parseToml(value) {
  const result = spawnSync(python, ['-c', 'import json, sys, tomllib; print(json.dumps(tomllib.loads(sys.stdin.read())))'], {
    input: value, encoding: 'utf8'
  });
  assert.equal(result.status, 0, result.stderr);
  return JSON.parse(result.stdout);
}

const pwsh = spawnSync('/bin/sh', ['-c', 'command -v pwsh'], { encoding: 'utf8' }).stdout.trim();

function testSetup(name, run) {
  test(`${name} (POSIX shell)`, (t) => run(t, setupHome(t), 'Script'));
  test(`${name} (PowerShell)`, { skip: !pwsh && 'PowerShell is not installed' }, (t) => run(t, setupHome(t, pwsh), 'PowerShell'));
}

function setupHome(t, pwsh) {
  const home = mkdtempSync(join(tmpdir(), 'ccload 客户端配置 '));
  t.after(() => rmSync(home, { recursive: true, force: true }));
  const bin = join(home, 'bin');
  mkdirSync(bin);
  if (!pwsh) symlinkSync(python, join(bin, 'python3'));

  return {
    claude: join(home, '.claude', 'settings.json'),
    codex: join(home, '.codex', 'config.toml'),
    auth: join(home, '.codex', 'auth.json'),
    run(script) {
      assert.equal(typeof script, 'string');
      const args = pwsh ? ['-NoProfile', '-NonInteractive', '-Command', script] : ['-c', script];
      return spawnSync(pwsh || '/bin/sh', args, {
        cwd: home,
        env: { HOME: home, PATH: bin },
        encoding: 'utf8'
      });
    }
  };
}

function assertBackup(path, original) {
  const prefix = basename(path) + '.bak.';
  const backups = readdirSync(dirname(path)).filter((name) => name.startsWith(prefix) && name.length > prefix.length);
  assert.equal(backups.length, 1);
  assert.equal(readFileSync(join(dirname(path), backups[0]), 'utf8'), original);
}

test('client configuration preserves gateway URLs and token values', () => {
  const token = 'sk-test';
  const snippets = buildClientConfigSnippets('https://gateway.example:8443/', token);
  assert.deepEqual(JSON.parse(snippets.claudeCode), { env: {
    ANTHROPIC_BASE_URL: 'https://gateway.example:8443', ANTHROPIC_AUTH_TOKEN: token
  } });
  const config = parseToml(snippets.codexToml);
  assert.equal(config.model_provider, 'ccload');
  assert.deepEqual(config.model_providers.ccload, {
    name: 'OpenAI', base_url: 'https://gateway.example:8443/v1', wire_api: 'responses',
    experimental_bearer_token: token, supports_websockets: true
  });
});

test('JSON and TOML preserve special characters in gateway URLs and tokens', () => {
  const snippets = buildClientConfigSnippets(specialOrigin, specialToken);
  assert.equal(JSON.parse(snippets.claudeCode).env.ANTHROPIC_AUTH_TOKEN, specialToken);
  assert.equal(JSON.parse(snippets.claudeCode).env.ANTHROPIC_BASE_URL, specialOrigin);
  const provider = parseToml(snippets.codexToml).model_providers.ccload;
  assert.equal(provider.base_url, specialOrigin + '/v1');
  assert.equal(provider.experimental_bearer_token, specialToken);
});

testSetup('client setup scripts create configuration in a clean home', (t, home, kind) => {
  const snippets = buildClientConfigSnippets('https://gateway.example:8443/', 'sk-test');
  const claude = home.run(snippets['claude' + kind]);
  assert.equal(claude.status, 0, claude.stderr);
  assert.deepEqual(JSON.parse(readFileSync(home.claude, 'utf8')), JSON.parse(snippets.claudeCode));

  const codex = home.run(snippets['codex' + kind]);
  assert.equal(codex.status, 0, codex.stderr);
  assert.deepEqual(parseToml(readFileSync(home.codex, 'utf8')), parseToml(snippets.codexToml));
  assert.equal(existsSync(home.auth), false);
});

testSetup('client setup preserves Unicode and literal token content', (t, home, kind) => {
  const token = specialToken + "\n'@\n‘令牌’😼";
  const snippets = buildClientConfigSnippets('https://gateway.example', token);
  for (const script of [snippets['claude' + kind], snippets['codex' + kind]]) {
    const result = home.run(script);
    assert.equal(result.status, 0, result.stderr);
  }
  assert.deepEqual(JSON.parse(readFileSync(home.claude, 'utf8')), JSON.parse(snippets.claudeCode));
  assert.deepEqual(parseToml(readFileSync(home.codex, 'utf8')), parseToml(snippets.codexToml));
  assert.equal(existsSync(home.auth), false);
});

testSetup('Claude Code setup merges existing settings and backs up the original', (t, home, kind) => {
  const original = '{"model":"opus","env":{"KEEP_ME":"yes","ANTHROPIC_AUTH_TOKEN":"old"}}\n';
  mkdirSync(dirname(home.claude));
  writeFileSync(home.claude, original);

  const script = buildClientConfigSnippets(specialOrigin, specialToken)['claude' + kind];
  const first = home.run(script);
  assert.equal(first.status, 0, first.stderr);
  const merged = readFileSync(home.claude, 'utf8');
  assert.deepEqual(JSON.parse(merged), {
    model: 'opus',
    env: { KEEP_ME: 'yes', ANTHROPIC_AUTH_TOKEN: specialToken, ANTHROPIC_BASE_URL: specialOrigin }
  });
  assertBackup(home.claude, original);

  const second = home.run(script);
  assert.equal(second.status, 0, second.stderr);
  assert.equal(readFileSync(home.claude, 'utf8'), merged);
});

testSetup('Claude Code setup leaves unreadable settings intact', (t, home, kind) => {
  const script = buildClientConfigSnippets('https://gateway.example', 'sk-test')['claude' + kind];
  mkdirSync(dirname(home.claude));
  for (const original of ['{"env":', '{"env":"invalid"}']) {
    writeFileSync(home.claude, original);
    assert.ok(home.run(script).status > 0);
    assert.equal(readFileSync(home.claude, 'utf8'), original);
  }
});

testSetup('Codex setup migrates login-based config without changing stored credentials', (t, home, kind) => {
  const original = `model_provider = 'other'
model = 'keep-model'

[model_providers.other]
name = 'Other'
base_url = 'https://other.example/v1'

[model_providers.ccload]
name = 'Old ccLoad'
base_url = 'https://old.example/v1'
requires_openai_auth = true
supports_websockets = false
request_max_retries = 2

[profiles.local]
model_provider = 'other'
`;
  mkdirSync(dirname(home.codex));
  writeFileSync(home.codex, original);
  const auth = '{"OPENAI_API_KEY":"other-provider-key"}';
  writeFileSync(home.auth, auth);

  const script = buildClientConfigSnippets(specialOrigin, specialToken)['codex' + kind];
  const first = home.run(script);
  assert.equal(first.status, 0, first.stderr);
  const merged = readFileSync(home.codex, 'utf8');
  assert.deepEqual(parseToml(merged), {
    model_provider: 'ccload',
    model: 'keep-model',
    model_providers: {
      other: { name: 'Other', base_url: 'https://other.example/v1' },
      ccload: {
        name: 'OpenAI', base_url: specialOrigin + '/v1', wire_api: 'responses',
        experimental_bearer_token: specialToken, supports_websockets: true, request_max_retries: 2
      }
    },
    profiles: { local: { model_provider: 'other' } }
  });
  assert.equal(readFileSync(home.auth, 'utf8'), auth);
  assertBackup(home.codex, original);

  const second = home.run(script);
  assert.equal(second.status, 0, second.stderr);
  assert.equal(readFileSync(home.codex, 'utf8'), merged);
});

testSetup('Codex setup merges a quoted provider table with Windows line endings', (t, home, kind) => {
  const snippets = buildClientConfigSnippets('https://gateway.example', 'sk-test');
  mkdirSync(dirname(home.codex));
  writeFileSync(home.codex, '[model_providers."ccload"] # gateway\r\nexperimental_bearer_token = "old"\r\n"supports_websockets" = false\r\n');
  const result = home.run(snippets['codex' + kind]);
  assert.equal(result.status, 0, result.stderr);
  assert.deepEqual(parseToml(readFileSync(home.codex, 'utf8')), parseToml(snippets.codexToml));
});

testSetup('Codex setup leaves config intact on invalid TOML or conflicting settings', (t, home, kind) => {
  const script = buildClientConfigSnippets('https://gateway.example', 'sk-test')['codex' + kind];
  mkdirSync(dirname(home.codex));

  for (const original of [
    '[model_providers.ccload\n',
    // The PowerShell script recognizes multiline strings and merges this file instead.
    ...(kind === 'Script' ? ['instructions = """\nmodel_provider = "example"\n"""\n'] : []),
    'profile = "dev"\n[profiles.dev]\nmodel_provider = "other"\n',
    '[model_providers.ccload]\nenv_key = "OTHER_KEY"\n',
    '[model_providers.ccload.auth]\ncommand = "get-token"\n',
    '[model_providers.ccload.gateway_oauth]\nissuer = "https://issuer.example"\n'
  ]) {
    writeFileSync(home.codex, original);
    const result = home.run(script);
    assert.ok(result.status > 0, result.stderr);
    assert.equal(readFileSync(home.codex, 'utf8'), original);
    assert.equal(existsSync(home.auth), false);
  }
});

test('PowerShell setup keeps the formatting of existing Claude Code settings', { skip: !pwsh && 'PowerShell is not installed' }, (t) => {
  const home = setupHome(t, pwsh);
  mkdirSync(dirname(home.claude));
  writeFileSync(home.claude, '{\r\n\t"since": "2026-01-02T03:04:05Z",\r\n\t"hooks": [{ "env": "a && b" }],\r\n\t"env": {}\r\n}');
  const result = home.run(buildClientConfigSnippets('https://gateway.example', 'sk-test').claudePowerShell);
  assert.equal(result.status, 0, result.stderr);
  assert.equal(readFileSync(home.claude, 'utf8'), '{\r\n\t"since": "2026-01-02T03:04:05Z",\r\n\t"hooks": [{ "env": "a && b" }],\r\n\t"env": {\r\n' +
    '    "ANTHROPIC_BASE_URL": "https://gateway.example",\r\n    "ANTHROPIC_AUTH_TOKEN": "sk-test"\r\n  }\r\n}');
});

test('PowerShell setup ignores TOML syntax inside strings, arrays and comments', { skip: !pwsh && 'PowerShell is not installed' }, (t) => {
  const home = setupHome(t, pwsh);
  mkdirSync(dirname(home.codex));
  writeFileSync(home.codex, `# model_provider = "comment"
instructions = """
model_provider = "text"
[model_providers.ccload]
"""
notify = [
  ["model_provider = 1"], # ]
]
[projects."C:\\\\work"]
trust_level = "trusted"`);
  const original = parseToml(readFileSync(home.codex, 'utf8'));
  const snippets = buildClientConfigSnippets('https://gateway.example', 'sk-test');
  const result = home.run(snippets.codexPowerShell);
  assert.equal(result.status, 0, result.stderr);
  assert.deepEqual(parseToml(readFileSync(home.codex, 'utf8')), { ...original, ...parseToml(snippets.codexToml) });
});

test('PowerShell setup refuses Codex layouts it cannot edit in place', { skip: !pwsh && 'PowerShell is not installed' }, (t) => {
  const home = setupHome(t, pwsh);
  mkdirSync(dirname(home.codex));
  for (const original of [
    'model_providers = { ccload = { name = "Inline" } }\n',
    'model_providers.ccload.name = "Dotted"\n',
    '[model_providers]\nccload = { name = "Inline" }\n',
    'profile = "dev"\nprofiles = { dev = { model_provider = "other" } }\n'
  ]) {
    writeFileSync(home.codex, original);
    assert.ok(home.run(buildClientConfigSnippets('https://gateway.example', 'sk-test').codexPowerShell).status > 0, original);
    assert.equal(readFileSync(home.codex, 'utf8'), original);
  }
});
