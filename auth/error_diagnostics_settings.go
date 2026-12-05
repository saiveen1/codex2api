package auth

// ErrorDiagnosticsEnabled reports whether to collect request error diagnostics.
// The zero value is enabled so callers do not need to initialize a test Store.
func (s *Store) ErrorDiagnosticsEnabled() bool {
	return s == nil || !s.errorDiagnosticsDisabled.Load()
}

// SetErrorDiagnosticsEnabled publishes the current request diagnostics setting.
func (s *Store) SetErrorDiagnosticsEnabled(enabled bool) {
	s.errorDiagnosticsDisabled.Store(!enabled)
}
