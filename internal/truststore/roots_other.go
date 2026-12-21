//go:build !darwin

package truststore

// fallback: Go's verifier already reads this system's trust store.
const fallback = false

func computerTrust() trust { return trust{} }
