import { spawnSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync, writeFileSync } from 'node:fs';
import { homedir } from 'node:os';
import { join, resolve } from 'node:path';

const engineId = 'magpie-claude';
const gatewayUrl = 'http://127.0.0.1:3425';
const gatewayKey = 'magpie-openmausbot';
const modelId = /^[a-z0-9][a-z0-9._:/-]*(?:\[1m\])?$/i;

function isObject(value) {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function readConfig(path) {
  let contents;
  try {
    contents = readFileSync(path, 'utf8');
  } catch (error) {
    if (error.code === 'ENOENT') return {};
    throw error;
  }
  let config;
  try {
    config = JSON.parse(contents.replace(/^\uFEFF/, ''));
  } catch {
    throw new Error('OpenMausBot config.json contains invalid JSON.');
  }
  if (!isObject(config) || (config.instances !== undefined && !isObject(config.instances))) {
    throw new Error('OpenMausBot config.json has an invalid instance map.');
  }
  return config;
}

function saveConfig(dataDir, path, config) {
  mkdirSync(dataDir, { recursive: true, mode: 0o700 });
  const staging = mkdtempSync(join(dataDir, '.magpie-claude-'));
  try {
    const temporary = join(staging, 'config.json');
    writeFileSync(temporary, JSON.stringify(config, null, 2) + '\n', { mode: 0o600 });
    renameSync(temporary, path);
  } finally {
    rmSync(staging, { recursive: true, force: true });
  }
}

function main() {
  const cli = spawnSync('claude', ['--version'], { stdio: 'ignore', timeout: 10000, killSignal: 'SIGKILL' });
  if (cli.status !== 0) throw new Error('Claude Code is required in the OpenMausBot server image.');

  const dataDir = resolve(process.env.OMB_DATA_DIR || join(homedir(), '.openmausbot'));
  const path = join(dataDir, 'config.json');
  const configDir = join(dataDir, 'providers', engineId);
  const config = readConfig(path);
  const existing = config.instances?.[engineId];
  if (Object.hasOwn(config.instances ?? {}, engineId) && (
    existing?.driver !== 'claudeAgent' || existing.config?.configDir !== configDir
    || existing.environment?.ANTHROPIC_BASE_URL !== gatewayUrl
    || existing.environment?.ANTHROPIC_API_KEY !== gatewayKey
    || existing.environment?.ANTHROPIC_AUTH_TOKEN !== gatewayKey
  )) {
    console.log('Keeping the existing OpenMausBot magpie-claude engine.');
    return;
  }

  const catalog = JSON.parse(readFileSync('/magpie-engine/catalog.json', 'utf8'));
  if (!isObject(catalog.instances) || !Array.isArray(catalog.models)) {
    throw new Error('Magpie returned an invalid OpenMausBot engine catalog.');
  }
  const models = [...new Set(catalog.models.filter(id => typeof id === 'string' && modelId.test(id) && id !== 'default'))];
  if (!models.length) throw new Error('Magpie returned no model IDs accepted by the OpenMausBot Claude engine.');
  if (JSON.stringify(existing?.config?.endpointModels) === JSON.stringify(models)) return;

  if (!config.instances || !Object.keys(config.instances).length) {
    // These built-in engines are newer than the fleet bundled by the Magpie adapter.
    config.instances = {};
    for (const [id, instance] of Object.entries(catalog.instances)) {
      if (id === 'claude') {
        config.instances.kiro ??= { driver: 'kiroAgent' };
        config.instances.devin ??= { driver: 'devinAgent' };
      }
      config.instances[id] = instance;
    }
    config.instances.omp ??= { driver: 'ompAgent' };
  }
  config.instances[engineId] = existing
    ? { ...existing, config: { ...existing.config, endpointModels: models } }
    : {
        driver: 'claudeAgent',
        displayName: 'Magpie (Claude Code)',
        access: 'custom',
        config: { configDir, requireApiKey: true, endpointModels: models },
        environment: {
          ANTHROPIC_BASE_URL: gatewayUrl,
          ANTHROPIC_AUTH_TOKEN: gatewayKey,
          ANTHROPIC_API_KEY: gatewayKey,
        },
      };
  saveConfig(dataDir, path, config);
}

try {
  main();
} catch (error) {
  console.error(error instanceof Error && !error.code && !(error instanceof SyntaxError)
    ? error.message
    : 'Unable to configure the OpenMausBot Magpie Claude engine. Check the engine catalog and workspace volume.');
  process.exitCode = 1;
}
