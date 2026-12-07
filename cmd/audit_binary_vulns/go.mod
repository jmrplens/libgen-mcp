// A module of its own, so golang.org/x/vuln and what it brings (x/tools,
// x/mod, x/telemetry) stay out of the server's go.mod. See doc.go.
module github.com/jmrplens/libgen-mcp/v2/cmd/audit_binary_vulns

go 1.27.4

require (
	go.yaml.in/yaml/v3 v3.0.6
	golang.org/x/vuln v1.10.0
)

require (
	golang.org/x/mod v0.43.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/telemetry v0.0.0-20261116191925-e77a43154acb // indirect
	golang.org/x/tools v0.53.0 // indirect
)
