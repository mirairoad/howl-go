// Package jobs is the toy app's background work: one file per job under this
// tree, each a jobs.Define(jobs.Spec[D]{…}) naming its event, its queue and the
// Go type of its payload.
//
// fsjobs crawls the tree into jobs_gen.go, and boot registers the result in
// one line. The directories are organisation, nothing more — tasks/ for work
// something asks for, scheduled/ for work the clock asks for — because a job's
// name is the event in its Spec, not its path.
package jobs
