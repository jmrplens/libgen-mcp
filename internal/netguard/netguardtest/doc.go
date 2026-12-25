// Package netguardtest keeps a unit suite off the network.
//
// A test that forgets to point a client at its own fixture does not fail: it
// asks the real host the client defaults to, and passes or hangs depending on
// what a server nobody here runs answers that day. [Run] takes the place of
// testing.M.Run in a package's TestMain and turns that into a failure at once,
// naming the host.
//
// It is imported by tests only.
package netguardtest
