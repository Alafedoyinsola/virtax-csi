package driver

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Alafedoyinsola/virtax-csi/internal/virtax"
)

// said turns virtax's refusal into one the CSI sidecars act on: they repeat a call that was UNAVAILABLE or ABORTED,
// and must not take virtax's own INVALID_ARGUMENT or NOT_FOUND for one about the request they made.
func said(doing string, err error) error {
	if err == nil {
		return nil
	}
	refused := status.Convert(err)
	code := codes.Internal
	switch refused.Code() {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled, codes.ResourceExhausted, codes.FailedPrecondition:
		code = refused.Code()
	}
	if virtax.Is(err, virtax.OutcomeUnknown) || virtax.Passes(err) {
		code = codes.Unavailable
	}
	return status.Errorf(code, "%s: virtax says: %s", doing, refused.Message())
}

func wrong(format string, args ...any) error {
	return status.Errorf(codes.InvalidArgument, format, args...)
}

func busy(id string) error { return status.Errorf(codes.Aborted, "another call is working on %s", id) }
