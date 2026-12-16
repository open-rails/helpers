// Package hostkit provides shared HTTP host plumbing for Go/Gin applications
// that embed AuthKit, ContentKit, OpenRails, and User Intelligence.
//
// Every component compiles its static configuration once at startup so hot
// request paths avoid per-request URL parsing, filesystem stat calls, map
// allocations, linear slice scans, string-sniffed error classification, and
// response-buffering JSON rewrites.
package hostkit
