//go:build !unix

package hub

func acquireFileLock(string) (func(), error) {
	return func() {}, nil
}
