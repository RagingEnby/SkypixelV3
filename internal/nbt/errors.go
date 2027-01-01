package nbt

// ItemDecodeError is returned for item data that cannot be decoded. It ports
// Python's ItemDecodeError. The message is the Python text. Compare errors
// with errors.Is against the sentinels below; a cause, when there is one, is
// available through errors.Unwrap.
type ItemDecodeError struct {
	msg string
	err error
}

func (e *ItemDecodeError) Error() string { return e.msg }

// Unwrap returns the low-level cause, or nil.
func (e *ItemDecodeError) Unwrap() error { return e.err }

// Is reports whether target is an ItemDecodeError with the same message, so
// an error with a cause still matches its sentinel.
func (e *ItemDecodeError) Is(target error) bool {
	other, ok := target.(*ItemDecodeError)
	return ok && other.msg == e.msg
}

// The decode errors. Each message is the Python text.
var (
	// ErrNotText is returned by DecodeAny for a value that is not a string.
	ErrNotText = &ItemDecodeError{msg: "Expected base64 item data as text."}
	// ErrBase64 is returned for text that is not strict base64.
	ErrBase64 = &ItemDecodeError{msg: "The item data is not valid base64."}
	// ErrMalformed is returned when the gzip or NBT data cannot be read.
	ErrMalformed = &ItemDecodeError{msg: "Cannot decode the item NBT data."}
	// ErrNotItemList is returned when the root is not {"i": [compounds]}.
	ErrNotItemList = &ItemDecodeError{msg: "Expected an NBT item list."}
	// ErrTooDeep is returned when the decoded item, with its petInfo JSON,
	// nests deeper than Python's recursion limit allows.
	ErrTooDeep = &ItemDecodeError{msg: "The item data is nested too deeply."}
	// ErrNoItems is returned by DecodeSingle when the list has no items.
	ErrNoItems = &ItemDecodeError{msg: "The item data contains no items."}
)

// wrap returns an error with the sentinel's message and the given cause.
func wrap(sentinel *ItemDecodeError, cause error) error {
	return &ItemDecodeError{msg: sentinel.msg, err: cause}
}
