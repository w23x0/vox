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
