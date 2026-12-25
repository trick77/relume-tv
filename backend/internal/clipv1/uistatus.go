package clipv1

// InFallback reports whether entertainment mode is currently latched on the REST
// fallback (the TV never opened its DTLS stream after activation). Read-only; the
// idle-off monitor uses it to apply the REST timeout on that path.
func (s *Server) InFallback() bool {
	return s.EntertainmentMode && s.stream.inFallback()
}

// UIStatus reports the current control state for the web UI (read-only).
func (s *Server) UIStatus() (mode string, dtlsUp, fallback bool) {
	fb := s.stream.inFallback()
	dtlsUp = s.stream.isUp()
	switch {
	case s.EntertainmentMode && !fb:
		mode = "entertainment"
	default:
		mode = "rest"
	}
	fallback = s.EntertainmentMode && fb
	return mode, dtlsUp, fallback
}

// LightsV1Snapshot returns the v1 light map for the web UI, or ok=false when no
// provider/Pro is wired yet or the read fails (read-only). It must not wait on the
// Pro: the UI snapshot is also built on the TV's descriptor and pairing requests.
// The concrete provider offers a non-blocking read; one without it is read directly.
func (s *Server) LightsV1Snapshot() (map[string]any, bool) {
	p := s.lightProvider()
	if p == nil {
		return nil, false
	}
	if nw, ok := p.(interface {
		LightsV1NoWait() (map[string]any, bool)
	}); ok {
		return nw.LightsV1NoWait()
	}
	m, err := p.LightsV1()
	if err != nil {
		return nil, false
	}
	return m, true
}

// UUIDForV1 maps a v1 light id to its Hue Bridge Pro UUID for the web UI. The
// concrete provider implements this; the clipv1 LightProvider interface does
// not, so this best-effort type-asserts and returns ok=false otherwise.
func (s *Server) UUIDForV1(v1id string) (string, bool) {
	p := s.lightProvider()
	if p == nil {
		return "", false
	}
	if u, ok := p.(interface {
		UUIDForV1(string) (string, bool)
	}); ok {
		return u.UUIDForV1(v1id)
	}
	return "", false
}

// V1ForUUID maps a Hue Bridge Pro UUID back to its v1 light id — the inverse of
// UUIDForV1. Used to intersect a turn-off target (Pro UUIDs) with the TV's current
// Ambilight membership (keyed by v1 id). Best-effort type-assert like UUIDForV1.
func (s *Server) V1ForUUID(uuid string) (string, bool) {
	p := s.lightProvider()
	if p == nil {
		return "", false
	}
	if u, ok := p.(interface {
		V1ForUUID(string) (string, bool)
	}); ok {
		return u.V1ForUUID(uuid)
	}
	return "", false
}
