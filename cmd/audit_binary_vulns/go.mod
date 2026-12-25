// A module of its own, so golang.org/x/vuln and what it brings (x/tools,
// x/mod, x/telemetry) stay out of the server's go.mod. See doc.go.
module github.com/jmrplens/libgen-mcp/v2/cmd/audit_binary_vulns

go 1.27.5

require (
	go.yaml.in/yaml/v4 v4.0.0
	golang.org/x/vuln v1.11.0
)

require (
	golang.org/x/mod v0.44.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/telemetry v0.0.0-20261221175618-fabedb13fb02 // indirect
	golang.org/x/tools v0.54.0 // indirect
)
