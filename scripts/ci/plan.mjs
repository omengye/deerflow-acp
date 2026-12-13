import { execFileSync } from 'node:child_process';
import { appendFileSync } from 'node:fs';
import { pathToFileURL } from 'node:url';

const full = { go: 'full', portable: true, desktop: true, buzz: true, team: true };

// Only narrow a PR when every Go path belongs to one known area. The SDK
// dispatcher, runtime core, dependencies and new packages take the broad path.
function goArea(path) {
  if (/^internal\/(learning|skillmaintenance|skilllearningtest)\/[^/]+$/.test(path) ||
      /^(internal\/runtime\/)?skill_\w+\.go$/.test(path)) return 'skills';
  if (/^internal\/(automation|channels)\/[^/]+$/.test(path) ||
      /^(automation|schedule_\w+|channel_\w+)\.go$/.test(path)) return 'schedules';
  if (/^internal\/memory\/[^/]+$/.test(path) ||
      /^(internal\/runtime\/)?memory(_\w+)?\.go$/.test(path)) return 'memory';
  return 'core';
}

export function plan(event, paths) {
  if (!['pull_request', 'push'].includes(event) || !paths?.length) return { ...full };
  const result = { go: 'none', portable: false, desktop: false, buzz: false, team: false };
  const areas = new Set();
  for (const path of paths) {
    if (path === 'go-harness/README.md') continue;
    if (path.startsWith('go-harness/')) {
      areas.add(goArea(path.slice('go-harness/'.length)));
    } else if (path.startsWith('bridge/')) {
      result.portable = result.desktop = result.buzz = result.team = true;
    } else if (path.startsWith('integrations/agent-team/')) {
      result.team = true;
    } else if (path.startsWith('integrations/buzz/')) {
      result.buzz = true;
    } else if (/^(desktop-app|desktop|resources|integrations\/cua-driver-tray)\//.test(path)) {
      result.desktop = true;
    } else if (/^scripts\/(ci\/|.*go.*test.*\.ps1$|test-go-harness\.ps1$)/.test(path) ||
               path.startsWith('.github/')) {
      return { ...full };
    } else if (/^(scripts\/|acp-.*\.ps1$|start\.|stop\.|daemon\.sh$)/.test(path) ||
               /^docs\/(go-acp-portable|harness-reliability-20261012|skill-business-suites|deerflow-capabilities|channel-plugins)\.md$/.test(path)) {
      // Both portable assemblers copy these files into the package.
      result.desktop = result.portable = true;
    } else if (/^docs\/(go-native-tools|search-plugins|eino-external-acp|model-output-limits|skill-python-support-20261018|eino-three-iterations-20261004)\.md$/.test(path)) {
      result.desktop = true;
    } else if (!/^(docs\/|[^/]+\.md$|\.gitignore$)/.test(path)) {
      // A new build input must not silently turn into a docs-only change.
      areas.add('core');
    }
  }
  if (areas.has('core') || areas.size > 1) {
    return { ...full, go: event === 'push' ? 'regression' : 'full' };
  }
  if (areas.has('schedules')) result.buzz = result.desktop = true;
  if (areas.size) {
    result.go = event === 'push' ? 'regression' : [...areas][0];
    if (event === 'push') result.portable = true;
  }
  return result;
}

export function changedPaths(base, head) {
  if (![base, head].every(sha => /^[a-f0-9]{40}$/.test(sha) && !/^0+$/.test(sha))) return null;
  try {
    // Compare the actual merge result to its base. Include both ends of a
    // rename, even when the destination is in docs. Never emit paths to YAML.
    return execFileSync('git', ['diff', '--no-renames', '--name-only', '-z', base, head, '--'],
      { encoding: 'utf8', maxBuffer: 16 * 1024 * 1024 }).split('\0').filter(Boolean);
  } catch {
    console.warn('Cannot determine the changed files. Running all checks.');
    return null;
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const { GITHUB_EVENT_NAME, BASE_SHA, GITHUB_SHA, GITHUB_OUTPUT } = process.env;
  const selection = plan(GITHUB_EVENT_NAME, changedPaths(BASE_SHA, GITHUB_SHA));
  console.log(selection);
  for (const [key, value] of Object.entries(selection)) {
    appendFileSync(GITHUB_OUTPUT, key + '=' + value + '\n');
  }
}
