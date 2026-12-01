package tmpbbs

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
)

// A Tripcoder calculates tripcodes from a salt and user input.
type Tripcoder struct {
	superuserTripcodes map[string]struct{}
	salt               []byte
}

const randomSaltLength = 10 // 10 random bytes (80 bits of entropy) Crockford encodes to a 16 character string

var (
	errInvalidTripcode = errors.New("tripcode must be 10 lowercase hex characters")
	tripcodeRegexp     = regexp.MustCompile(`^[0-9a-f]{10}$`)
)

// NewTripcoder returns a new Tripcoder with the passed in salt. If the salt
// is empty 10 random bytes are generated that are Crockford Base 32 encoded to
// a 16 character salt.
func NewTripcoder(salt string, superuserTripcodes []string, randReader io.Reader) (*Tripcoder, error) {
	var saltBytes []byte

	if salt == "" {
		randomBytes := make([]byte, randomSaltLength)

		_, err := io.ReadFull(randReader, randomBytes)
		if err != nil {
			return nil, err
		}

		salt = crockfordEncoding.EncodeToString(randomBytes)
		slog.Info("generated tripcode salt", "salt", salt)
	}

	saltBytes = []byte(salt)

	tripcoder := &Tripcoder{
		salt:               saltBytes,
		superuserTripcodes: make(map[string]struct{}),
	}
	for _, tripcode := range superuserTripcodes {
		if !tripcodeRegexp.MatchString(tripcode) {
			return nil, fmt.Errorf("%w: %q", errInvalidTripcode, tripcode)
		}

		tripcoder.superuserTripcodes[tripcode] = struct{}{}
	}

	return tripcoder, nil
}

func (tc Tripcoder) code(input string) (string, string) {
	name, secret, found := strings.Cut(input, "#")
	if !found || secret == "" {
		return name, ""
	}

	hash := hmac.New(sha256.New, tc.salt)
	hash.Write([]byte(input)) //nolint:errcheck // can't error

	return name, hex.EncodeToString(hash.Sum(nil)[:5])
}

func (tc Tripcoder) isSuperuser(tripcode string) bool {
	_, found := tc.superuserTripcodes[tripcode]

	return found
}
