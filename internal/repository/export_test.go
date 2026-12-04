package repository

// Validate checks a spec the way the reader does before it uses one.
func (s *Spec) Validate() error { return s.validate() }
