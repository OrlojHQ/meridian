package app

// WaitRuntimeLifetimeExtensions waits for background lifetime extensions.
// It exists only in tests.
func (s *Service) WaitRuntimeLifetimeExtensions() {
	s.lifetimeWG.Wait()
}
