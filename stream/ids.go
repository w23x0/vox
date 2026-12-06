package stream

import (
	"encoding/hex"
	"fmt"
)

func parseTokenIDs(ss []string) ([]TokenID, error) {
	ids := make([]TokenID, 0, len(ss))
	for _, s := range ss {
		b, err := hex.DecodeString(s)
		if err != nil || len(b) != len(TokenID{}) {
			return nil, fmt.Errorf("%w：凭证编号 %q 无效", ErrBadRequest, s)
		}
		var id TokenID
		copy(id[:], b)
		ids = append(ids, id)
	}
	return ids, nil
}

// ParseTokenID 是 TokenID.String 的逆操作。
func ParseTokenID(s string) (TokenID, error) {
	ids, err := parseTokenIDs([]string{s})
	if err != nil {
		return TokenID{}, err
	}
	return ids[0], nil
}

func (t TokenID) MarshalText() ([]byte, error) { return []byte(t.String()), nil }

func (t *TokenID) UnmarshalText(b []byte) error {
	id, err := ParseTokenID(string(b))
	if err != nil {
		return err
	}
	*t = id
	return nil
}
