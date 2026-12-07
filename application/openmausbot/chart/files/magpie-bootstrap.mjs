import { spawnSync } from 'node:child_process';
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';

const configDir = join(process.env.XDG_CONFIG_HOME ?? '/config', 'magpie');
const providersPath = join(configDir, 'providers.json');
const secretPath = '/provider-secret/providers.json';
const maxAttempts = 3;

function readProviders(path) {
  let contents;
  try {
    contents = readFileSync(path);
  } catch {
    throw new Error('Unable to read providers.json. Check the configured provider Secret and key.');
  }
  let providers;
  try {
    providers = JSON.parse(contents.toString('utf8').replace(/^\uFEFF/, ''))?.providers;
  } catch {
    throw new Error('providers.json contains invalid JSON.');
  }
  if (!Array.isArray(providers) || providers.length === 0) {
    throw new Error('providers.json must contain a non-empty providers array.');
  }
  const ids = new Set();
  for (const provider of providers) {
    const id = provider?.id;
    if (typeof id !== 'string' || !id.trim() || ids.has(id)) {
      throw new Error('Each provider in providers.json must have a unique, non-empty id.');
    }
    if (provider.refreshEvery != null && typeof provider.refreshEvery !== 'string') {
      throw new Error('Provider refreshEvery must be a string.');
    }
    ids.add(id);
  }
  return { contents, providers };
}

function seedProviders(contents) {
  mkdirSync(configDir, { recursive: true, mode: 0o700 });
  const staging = mkdtempSync(join(configDir, '.providers-'));
  try {
    const file = join(staging, 'providers.json');
    writeFileSync(file, contents, { mode: 0o600 });
    renameSync(file, providersPath);
  } finally {
    rmSync(staging, { recursive: true, force: true });
  }
}

function discoveryEnabled(provider) {
  return !provider.off && !provider.listOff
    && provider.refreshEvery?.trim().toLowerCase() !== 'off'
    && (!provider.noModels || provider.models?.length > 0);
}

async function refreshProvider(id) {
  for (let attempt = 0; attempt < maxAttempts; attempt++) {
    if (attempt > 0) await sleep(1000 * 2 ** (attempt - 1));
    const result = spawnSync('magpie', ['provider', 'models', id], {
      timeout: 35_000,
      killSignal: 'SIGKILL',
      stdio: 'ignore',
    });
    if (result.status === 0) return true;
  }
  return false;
}

async function refreshProviders(providers) {
  for (const [index, provider] of providers.entries()) {
    if (!discoveryEnabled(provider)) continue;
    if (await refreshProvider(provider.id)) continue;
    const label = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,100}$/.test(provider.id)
      ? provider.id
      : `entry ${index + 1}`;
    console.error(`Model discovery failed for Magpie provider ${label} after ${maxAttempts} attempts.`);
  }
}

async function waitForCatalog() {
  const url = `http://${process.env.MAGPIE_ADDR}/v1/models?kind=chat`;
  for (let attempt = 0; attempt < maxAttempts; attempt++) {
    if (attempt > 0) await sleep(1000 * 2 ** (attempt - 1));
    try {
      const response = await fetch(url, {
        headers: { Authorization: 'Bearer magpie-openmausbot' },
        signal: AbortSignal.timeout(5000),
      });
      const models = response.ok ? (await response.json()).data : null;
      if (Array.isArray(models) && models.some(model => typeof model?.id === 'string' && model.id.trim())) {
        return true;
      }
    } catch {
      // Gateway startup and catalog reads are retried within this check.
    }
  }
  return false;
}

function stageOpenMausBotCatalog() {
  const staging = mkdtempSync(join(configDir, '.openmausbot-'));
  try {
    const result = spawnSync('magpie', ['openmausbot', 'provider', 'magpie'], {
      env: { ...process.env, OMB_DATA_DIR: staging },
      timeout: 35000,
      killSignal: 'SIGKILL',
      stdio: 'ignore',
    });
    if (result.status !== 0) {
      throw new Error('Magpie could not generate an OpenMausBot engine from its model catalog.');
    }

    // Magpie's adapter uses its API driver when Claude Code is in a separate container.
    const { instances } = JSON.parse(readFileSync(join(staging, 'config.json'), 'utf8'));
    const { magpie, ...instancesWithoutMagpie } = instances;
    const models = magpie?.config?.endpointModels ?? magpie?.config?.managedModels;
    if (!Array.isArray(models) || !models.length) {
      throw new Error('Magpie returned an empty OpenMausBot model list.');
    }

    const temporary = '/magpie-engine/.catalog.json';
    writeFileSync(temporary, JSON.stringify({ models, instances: instancesWithoutMagpie }));
    chmodSync(temporary, 0o640);
    renameSync(temporary, '/magpie-engine/catalog.json');
  } finally {
    rmSync(staging, { recursive: true, force: true });
  }
}

async function main() {
  process.umask(0o077);
  if (process.argv[1] === 'seed') {
    const { contents, providers } = readProviders(secretPath);
    seedProviders(contents);
    await refreshProviders(providers);
    return;
  }

  if (!(await waitForCatalog())) {
    console.error('Magpie returned no usable chat models. Retrying provider discovery.');
    const { providers } = readProviders(providersPath);
    await refreshProviders(providers);
    if (!(await waitForCatalog())) {
      throw new Error('Magpie still has no usable chat models. Check provider discovery and the exposed models in providers.json.');
    }
  }
  if (process.argv[1] === 'wait-and-stage') stageOpenMausBotCatalog();
}

try {
  await main();
} catch (error) {
  console.error(error instanceof Error && !error.code && !(error instanceof SyntaxError)
    ? error.message
    : 'Unable to initialize the Magpie model catalog.');
  process.exitCode = 1;
}
