package jobs

import (
	"net/http"
	"path"
	"strings"
)

// Mount serves a Dashboard or a Gateway from mux at a path, which is written
// once — so it can be a constant, or whatever the configuration says:
//
//	jobs.Mount(mux, "/admin/jobs", jobs.Dashboard(jobs.DashboardOptions{Hound: h, Guard: adminOnly}))
//	jobs.Mount(mux, os.Getenv("HOUND_PATH"), jobs.Gateway(jobs.GatewayOptions{Hound: h, Auth: token}))
//
// It is mux.Handle(at+"/", http.StripPrefix(at, h)) with the two strings kept
// in step. They have to be: the pattern needs the slash to match everything
// below it and the prefix must not have it, and a dashboard mounted with the
// two the other way round is a page whose stylesheet is a 404.
//
// at is taken as it comes from an environment variable: "admin/jobs",
// "/admin/jobs" and "/admin/jobs/" are one place, and "" and "/" are the root
// of mux, for a handler with a port of its own. It is a path and not a
// ServeMux pattern — a method, a host or a {wildcard} in it panics here
// rather than registering something StripPrefix will never match.
func Mount(mux *http.ServeMux, at string, h http.Handler) {
	if strings.ContainsAny(at, " \t{}") {
		panic("jobs: Mount takes a path, not a ServeMux pattern: " + at)
	}
	at = path.Clean("/" + at)
	if at == "/" {
		mux.Handle("/", h)
		return
	}
	mux.Handle(at+"/", http.StripPrefix(at, h))
}
