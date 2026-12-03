package server

// The unit tests assert the stop/start calls of an instance replacement right
// after the request, so they run it synchronously; the background path is
// covered by the end-to-end suites.
func init() {
	replaceInstanceAsync = false
}
