// Package constants holds small, widely-shared constant values that would
// otherwise be duplicated across the codebase.
package constants

// DummyAPIKey is used as a placeholder when connecting to OpenAI-compatible services
// that don't require authentication. Many services expect a token in the request
// header but don't validate it.
const DummyAPIKey = "not-needed"
