package powerdns

import "errors"

// Failure identifies a failed operation without retaining the request, response or transport error.
type Failure struct {
	Op         string
	Status     int
	ProviderID string
}

func (f Failure) Error() string { return "powerdns: " + f.Op + " failed" }

// SafeError gives callers only the fields they can log, even for a wrapped failure.
func (s *Service) SafeError(err error) Failure {
	if f, ok := errors.AsType[Failure](err); ok {
		return f
	}
	return Failure{Op: "request", ProviderID: s.ProviderID}
}

func apiError(err error) int {
	f, _ := errors.AsType[Failure](err)
	return f.Status
}
