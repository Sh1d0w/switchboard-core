CREATE TABLE IF NOT EXISTS workflows(
  id TEXT PRIMARY KEY, project_id TEXT NOT NULL, name TEXT NOT NULL, slug TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '', rev INTEGER NOT NULL DEFAULT 1, graph TEXT NOT NULL,
  created_by TEXT NOT NULL DEFAULT 'user', created INTEGER NOT NULL, updated INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS workflows_project ON workflows(project_id, name);
CREATE TABLE IF NOT EXISTS workflow_versions(
  workflow_id TEXT NOT NULL, rev INTEGER NOT NULL, graph TEXT NOT NULL, saved INTEGER NOT NULL,
  PRIMARY KEY(workflow_id, rev));
CREATE TABLE IF NOT EXISTS workflow_runs(
  id TEXT PRIMARY KEY, workflow_id TEXT NOT NULL, rev INTEGER NOT NULL, project_id TEXT NOT NULL,
  name TEXT NOT NULL DEFAULT '', host_thread TEXT NOT NULL DEFAULT '', starter TEXT NOT NULL DEFAULT '',
  started_by TEXT NOT NULL DEFAULT 'user', task TEXT NOT NULL DEFAULT '', status TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT '{}', error TEXT NOT NULL DEFAULT '',
  created INTEGER NOT NULL, updated INTEGER NOT NULL, ended INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS workflow_runs_project ON workflow_runs(project_id, created DESC);
CREATE INDEX IF NOT EXISTS workflow_runs_status ON workflow_runs(status);
CREATE TABLE IF NOT EXISTS workflow_steps(
  id TEXT PRIMARY KEY, run_id TEXT NOT NULL, block_id TEXT NOT NULL, generation INTEGER NOT NULL,
  pass INTEGER NOT NULL, thread_id TEXT NOT NULL DEFAULT '', status TEXT NOT NULL,
  stale_by TEXT NOT NULL DEFAULT '', outcome TEXT NOT NULL DEFAULT '', headline TEXT NOT NULL DEFAULT '',
  summary TEXT NOT NULL DEFAULT '', outputs TEXT NOT NULL DEFAULT '[]', issues TEXT NOT NULL DEFAULT '[]',
  refusals INTEGER NOT NULL DEFAULT 0, note TEXT NOT NULL DEFAULT '',
  started INTEGER NOT NULL, ended INTEGER NOT NULL DEFAULT 0,
  UNIQUE(run_id, block_id, generation, pass));
CREATE INDEX IF NOT EXISTS workflow_steps_thread ON workflow_steps(thread_id) WHERE thread_id <> '';
CREATE TABLE IF NOT EXISTS workflow_questions(
  id TEXT PRIMARY KEY, run_id TEXT NOT NULL, step_id TEXT NOT NULL DEFAULT '', block_id TEXT NOT NULL,
  kind TEXT NOT NULL, prompt TEXT NOT NULL, options TEXT NOT NULL DEFAULT '[]',
  answer TEXT NOT NULL DEFAULT '', note TEXT NOT NULL DEFAULT '', answered_by TEXT NOT NULL DEFAULT '',
  answered_at INTEGER NOT NULL DEFAULT 0, outdated INTEGER NOT NULL DEFAULT 0, created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS workflow_questions_run ON workflow_questions(run_id, created);
CREATE TABLE IF NOT EXISTS workflow_events(
  id INTEGER PRIMARY KEY AUTOINCREMENT, run_id TEXT NOT NULL, kind TEXT NOT NULL,
  action_key TEXT NOT NULL DEFAULT '', payload TEXT NOT NULL DEFAULT '{}', created INTEGER NOT NULL);
CREATE UNIQUE INDEX IF NOT EXISTS workflow_events_key ON workflow_events(run_id, action_key) WHERE action_key <> '';
