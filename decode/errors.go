package decode

import "errors"

var ErrBadComplexStream = errors.New("decode: malformed complex-packed stream")

// ErrCgoRequired was returned by the JPEG2000 (5.40) decoder on builds without
// CGo, back when template 5.40 was decoded by linking the system libopenjp2.
// JPEG2000 is now a pure-Go decode like every other supported packing, so
// nothing in this package returns this error any more.
//
// Deprecated: no decoder returns this error. Every packing this package
// supports decodes without CGo. The variable is retained so that callers doing
// errors.Is(err, decode.ErrCgoRequired) keep compiling; such a check is now
// always false and can be deleted.
var ErrCgoRequired = errors.New("decode: this packing requires a CGo build with the corresponding system library installed")
