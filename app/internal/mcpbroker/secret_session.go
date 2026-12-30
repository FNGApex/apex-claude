package mcpbroker

import "context"

type secretSessionKey struct{}

// Keep credentials out of context formatting. A POST can be delayed reading
// its body for longer than the lifetime of the authenticated session.
func (b *Broker) withSecretSession(ctx context.Context, auth string) context.Context {
	return context.WithValue(ctx, secretSessionKey{}, func(thread string) bool {
		id, ok := b.authenticate(auth)
		return ok && id == thread
	})
}

// SecretSessionValid rechecks HTTP authorization when queueing or resolving a
// prompt. Local callers without a broker request have no bearer to revalidate.
func SecretSessionValid(ctx context.Context, thread string) bool {
	valid, _ := ctx.Value(secretSessionKey{}).(func(string) bool)
	return valid == nil || valid(thread)
}
