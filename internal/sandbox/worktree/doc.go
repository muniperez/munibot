// Package worktree implements ports.WorktreeManager on top of the git CLI.
//
// Layout under Config.Root:
//
//	mirrors/<owner>/<name>.git  bare mirror per repository
//	worktrees/<id>              one checkout per attributed owner/branch
//	meta/<id>.json              attribution record for each worktree
//	preserved/<id>/             patches saved before cleanup
//
// Remote branches are fetched into refs/remotes/origin/*, so local refs such
// as munibot/task/... and munibot/job/... in the mirror are never clobbered
// by a fetch. Installation tokens are supplied per call through
// Config.Token and reach git only through its environment; they are never
// placed in URLs, arguments, or files.
package worktree
