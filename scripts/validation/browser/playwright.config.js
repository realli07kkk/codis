'use strict';

const path = require('path');
const { defineConfig, devices } = require('@playwright/test');

// The json reporter resolves PLAYWRIGHT_JSON_OUTPUT_NAME before its own
// outputFile, and `--reporter=list,json` replaces the reporter list from this
// config (a CLI json reporter without outputFile prints to stdout). Defaulting
// the env var here keeps external EIP runs (doc/validation §2.5) writing
// scripts/validation/browser/test-results/results.json.
process.env.PLAYWRIGHT_JSON_OUTPUT_NAME = process.env.PLAYWRIGHT_JSON_OUTPUT_NAME ||
      path.join(__dirname, 'test-results', 'results.json');

module.exports = defineConfig({
  testDir: './tests',
  // All specs drive one live Codis cluster; running them in parallel would let
  // ACL/QPS/PITR/RDB mutations race each other.
  workers: 1,
  timeout: 90 * 1000,
  expect: {
    timeout: 15 * 1000,
  },
  retries: 0,
  reporter: [
    ['list'],
    ['json', { outputFile: 'test-results/results.json' }],
  ],
  use: {
    baseURL: process.env.CODIS_FE_URL || 'http://127.0.0.1:8080',
    headless: true,
    trace: 'off',
  },
  projects: [
    {
      name: 'chromium',
      use: {
        ...devices['Desktop Chrome'],
        headless: true,
      },
    },
  ],
});
