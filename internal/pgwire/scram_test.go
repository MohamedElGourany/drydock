package pgwire

import (
	"strings"
	"testing"
)

// The example exchange of RFC 7677, section 3. Its user name is not empty, so the
// first message is set by hand.
func TestScramExampleOfTheRFC(t *testing.T) {
	s, err := newScram([]string{scramSHA256}, "pencil", nil, "prefer")
	if err != nil {
		t.Fatal(err)
	}
	s.nonce = "rOprNGfwEbeRWgbNEkqO"
	s.first()
	s.firstBare = "n=user,r=rOprNGfwEbeRWgbNEkqO"
	final, err := s.final([]byte("r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096"))
	if err != nil {
		t.Fatal(err)
	}
	want := "c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,p=dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ="
	if string(final) != want {
		t.Errorf("got  %s\nwant %s", final, want)
	}
	if err := s.verify([]byte("v=6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4=")); err != nil {
		t.Error(err)
	}
	for _, forged := range []string{"v=7rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4=", "v=", "", "e=other-error"} {
		if s.verify([]byte(forged)) == nil {
			t.Errorf("accepted %q", forged)
		}
	}
}

func TestScramRejectsBadChallenges(t *testing.T) {
	for _, challenge := range []string{
		"",
		"r=NONCE,s=AAAA,i=4096",               // nothing added to our nonce
		"r=somebody-else,s=AAAA,i=4096",       // not our nonce
		"r=NONCEx,s=not base64,i=4096",        //
		"r=NONCEx,s=AAAA,i=0",                 //
		"r=NONCEx,s=AAAA,i=99999999999999999", //
		"r=NONCEx,s=AAAA,i=2000000000",        // would take an hour
	} {
		s, err := newScram([]string{scramSHA256}, "x", nil, "prefer")
		if err != nil {
			t.Fatal(err)
		}
		s.first()
		if _, err := s.final([]byte(strings.ReplaceAll(challenge, "NONCE", s.nonce))); err == nil {
			t.Errorf("accepted %q", challenge)
		}
	}
}

func TestScramChoosesTheBinding(t *testing.T) {
	both := []string{scramSHA256Plus, scramSHA256}
	tests := []struct {
		offered []string
		binding string
		mode    string
		header  string // "" if it has to fail
	}{
		{both, "hash", "prefer", "p=tls-server-end-point,,"},
		{both, "hash", "require", "p=tls-server-end-point,,"},
		{both, "hash", "disable", "n,,"},
		{both, "", "prefer", "n,,"},
		{both, "", "require", ""},
		// "y" says that the client could have done it. If the server had offered it
		// and someone removed that, the server notices here.
		{both[1:], "hash", "prefer", "y,,"},
		{both[1:], "hash", "require", ""},
		{[]string{"OTHER"}, "", "prefer", ""},
	}
	for _, test := range tests {
		s, err := newScram(test.offered, "x", []byte(test.binding), test.mode)
		got := ""
		if err == nil {
			got = s.header
		}
		if got != test.header {
			t.Errorf("%v: got %q, %v", test, got, err)
		}
	}
}
