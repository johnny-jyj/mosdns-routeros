module devcheck

go 1.25.0

require (
	github.com/go-routeros/routeros/v3 v3.0.1
	github.com/miekg/dns v1.1.72
)

require (
	golang.org/x/mod v0.31.0 // indirect
	golang.org/x/net v0.48.0 // indirect
	golang.org/x/sync v0.19.0 // indirect
	golang.org/x/sys v0.41.0 // indirect
	golang.org/x/tools v0.40.0 // indirect
)

replace github.com/go-routeros/routeros/v3 => ../../../../../third_party/go-routeros
