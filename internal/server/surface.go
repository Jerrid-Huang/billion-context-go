package server

// isAcpCall reports whether name is executed locally instead of relayed to the
// upstream.
func (s *Server) isAcpCall(name string) bool {
	_, ok := s.acpNames[name]
	return ok
}
