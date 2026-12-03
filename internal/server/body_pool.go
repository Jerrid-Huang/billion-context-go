package server

// Client request bodies are large and short-lived. Reusing a couple of
// buffers keeps a 100 MiB transcript from being allocated (and zeroed) on
// every turn; callers that forget to release simply allocate normally.
var clientBodyPool = make(chan []byte, 2)

// Only modest bodies are pooled. A multi-megabyte transcript is rare, and
// keeping the two largest ever-seen bodies alive costs more RSS than the next
// allocation saves (the 128 MiB cap let ~160 MiB sit idle).
const maxPooledClientBody = 16 << 20

func acquireClientBody(size int) []byte {
	select {
	case buf := <-clientBodyPool:
		if cap(buf) >= size {
			return buf[:size]
		}
	default:
	}
	return make([]byte, size)
}

func releaseClientBody(buf []byte) {
	if cap(buf) == 0 || cap(buf) > maxPooledClientBody {
		return
	}
	select {
	case clientBodyPool <- buf[:0]:
	default:
	}
}
