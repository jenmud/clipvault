package nest

import "testing"

func TestForBrowser(t *testing.T) {
	in := "m=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=candidate: 1 udp 2113939711 192.0.2.1 19305 typ host\r\na=sendrecv\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\na=candidate:7 1 udp 1 192.0.2.2 1 typ host\r\na=sendonly\r\n"
	want := "m=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=candidate:1 1 udp 2113939711 192.0.2.1 19305 typ host\r\na=sendonly\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\na=candidate:7 1 udp 1 192.0.2.2 1 typ host\r\na=sendonly\r\n"
	if got := forBrowser(in); got != want {
		t.Errorf("%q", got)
	}
}
