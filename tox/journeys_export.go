package main

// journeys_export.go — helpers for exporting and replaying a journey. The
// journey JSON is the record; entrySteps picks the client-driven steps a replay
// (or an external runner) should drive.

import (
	"regexp"
	"strings"
)

// ---------- helpers shared with replay ----------

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string) string {
	s = slugRe.ReplaceAllString(strings.ToLower(s), "-")
	s = strings.Trim(s, "-")
	if s == "" {
		return "root"
	}
	if len(s) > 48 {
		s = s[:48]
	}
	return s
}

// entrySteps returns the steps a client drove: tagged steps whose caller is not
// itself a service inside the journey. With scope "all" every step is kept.
func entrySteps(d JourneyDetail, scope string) []JourneyStep {
	if scope == "all" {
		return d.Steps
	}
	served := map[string]struct{}{}
	for _, st := range d.Steps {
		served[st.Service] = struct{}{}
	}
	var out []JourneyStep
	for _, st := range d.Steps {
		if st.Attribution != "header" {
			continue
		}
		if _, internal := served[st.Caller]; internal {
			continue
		}
		out = append(out, st)
	}
	if len(out) == 0 { // single-service journey: the caller may be a pod too
		for _, st := range d.Steps {
			if st.Attribution == "header" {
				out = append(out, st)
			}
		}
	}
	return out
}
