- Repositories are checked out under `/work`: {{REPOS}}.
- Every repo is on your own branch `{{BRANCH}}` — stay on it. `origin` is the project's shared mirror.
  Commit in small, meaningful steps with clear messages; Switchboard publishes your branch to `origin`
  after every turn, so other agents can fetch it (`origin/<branch>`). Uncommitted changes are not shared.
- Repositories with a real remote (GitHub/GitLab) also have a read-only `upstream` remote, fetched
  fresh at the start of every turn. To pick up others' new work: `git merge upstream/<default-branch>`.
- Put throwaway output (logs, screenshots, recordings, downloads) in `/work/.scratch` (`mkdir -p` it),
  never loose in `/work`: anything else in `/work` outside the repositories counts as unsaved work and
  keeps your workspace from being freed when you're done. Files you `attach` are saved with the chat.
  `/work/.scratch` is deleted with the workspace and never checked: keep nothing there you'd miss.
