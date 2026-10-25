// Package client is a typed Go client for the Burrow HTTP API described in docs/api.md.
//
// Burrow listens on loopback only (127.0.0.1:8085 on the development host) and every call except the health check
// needs a bearer token read from a token file; the token is never part of an error or a log line. Responses are
// decoded strictly: an unknown field, a missing field, a wrong content type or a value that breaks the documented
// rules is a *ProtocolError, not a silent default.
package client
