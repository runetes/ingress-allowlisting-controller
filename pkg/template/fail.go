package template

import (
	"errors"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
)

// DefaultFailReason is the reason of fail(message), which names none.
const DefaultFailReason = "TemplateFailed"

// FailError is what an expression raises with fail(reason, message): the author of the template
// says that this target cannot be handled, as opposed to the template being broken. The
// controllers leave the target untouched and report it as a Warning Event with the reason.
type FailError struct {
	Reason  string
	Message string
}

func (e *FailError) Error() string { return e.Reason + ": " + e.Message }

// AsFail returns the FailError an evaluation error wraps, if any.
func AsFail(err error) (*FailError, bool) {
	var f *FailError
	if errors.As(err, &f) {
		return f, true
	}
	return nil, false
}

// failFunctions declares fail(message) and fail(reason, message). Their result is dynamic so they
// fit any branch of a conditional.
func failFunctions() cel.EnvOption {
	return cel.Function("fail",
		cel.Overload("fail_string", []*cel.Type{cel.StringType}, cel.DynType,
			cel.UnaryBinding(func(message ref.Val) ref.Val {
				m, ok := message.(types.String)
				if !ok {
					return types.NoSuchOverloadErr()
				}
				return types.WrapErr(&FailError{Reason: DefaultFailReason, Message: string(m)})
			})),
		cel.Overload("fail_string_string", []*cel.Type{cel.StringType, cel.StringType}, cel.DynType,
			cel.BinaryBinding(func(reason, message ref.Val) ref.Val {
				r, okR := reason.(types.String)
				m, okM := message.(types.String)
				if !okR || !okM {
					return types.NoSuchOverloadErr()
				}
				return types.WrapErr(&FailError{Reason: string(r), Message: string(m)})
			})),
	)
}
