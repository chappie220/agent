import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { DEFAULT_WEB_TASK_MODE, buildWebCreateTaskPayload } from '../src/taskMode.ts';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

test('web task mode defaults to conversation', () => {
  assert.equal(DEFAULT_WEB_TASK_MODE, 'conversation');
  const appSrc = fs.readFileSync(path.join(__dirname, '../src/App.tsx'), 'utf8');
  assert.match(appSrc, /useState<TaskMode>\(DEFAULT_WEB_TASK_MODE\)/);
});

test('conversation mode payload omits execution-only criteria and constraints', () => {
  const body = buildWebCreateTaskPayload({
    sessionId: 'default',
    mode: DEFAULT_WEB_TASK_MODE,
    goal: '  Explain SQLite WAL mode  ',
    acceptanceCriteria: 'report.txt contains PASS',
    constraints: 'read only',
    idempotencyKey: 'idem-conv-1',
  });
  assert.deepEqual(body, {
    session_id: 'default',
    mode: 'conversation',
    goal: 'Explain SQLite WAL mode',
    idempotency_key: 'idem-conv-1',
  });
});

test('explicit execution mode creates persistent execution task payload', () => {
  const body = buildWebCreateTaskPayload({
    sessionId: 'default',
    mode: 'execution',
    goal: '  Generate report.txt  ',
    acceptanceCriteria: '  report.txt contains PASS  ',
    constraints: '  notes/ only  ',
    idempotencyKey: 'idem-exec-1',
  });
  assert.deepEqual(body, {
    session_id: 'default',
    mode: 'execution',
    goal: 'Generate report.txt',
    acceptance_criteria: 'report.txt contains PASS',
    constraints: 'notes/ only',
    idempotency_key: 'idem-exec-1',
  });
});

test('web pairing help never tells users to read pairing code from server logs and disables env-locked provider fields', () => {
  const appSrc = fs.readFileSync(path.join(__dirname, '../src/App.tsx'), 'utf8');
  assert.doesNotMatch(appSrc, /printed in the server log/i);
  assert.match(appSrc, /pairing\.code/);
  assert.match(appSrc, /provider\.locked_fields/);
  assert.match(appSrc, /disabled=\{isFieldLocked\('base_url'\)\}/);
  assert.match(appSrc, /disabled=\{isFieldLocked\('model'\)\}/);
  assert.match(appSrc, /disabled=\{isFieldLocked\('api_key'\)\}/);
});
