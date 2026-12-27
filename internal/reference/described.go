package reference

// Described is the body of a response, or part of it, with what the body mentions.
// The mentions cover just what is in the body, so the two are only correct together.
type Described[T any] struct {
	Body     T
	Mentions *Mentions
}
