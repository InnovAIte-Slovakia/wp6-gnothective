package store

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// NewID — UUIDv7 (§5 "UUIDv7 všade — časovo usporiadateľné ID").
//
// Generujeme v aplikácii (core/store), NIE v DB: PG funkcie gen_random_uuid() /
// uuidv7 nie sú pre migrácie záväzné (decision record) a UUIDv7 vyžaduje
// 48-bit milisekundový časový pečiatok, ktorý DB default nedáva.
// Layout RFC 9562: time_ms(48) | ver(4)=7 | rand_a(12) | var(2)=10 | rand_b(62).
func NewID() pgtype.UUID {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand zlyhanie = nepokračovateľný stav (žiadne deterministické
		// fallback ID, aby sme nespôsobili kolíziu primárneho kľúča).
		panic(fmt.Sprintf("store: crypto/rand zlyhalo: %v", err))
	}
	ms := uint64(time.Now().UnixMilli())
	// Maska 0xff PRED konverziou = explicitný spodných 8 bitov: time_ms je
	// 48-bit, takže každý záber je zámerne krátený (CWE-190/G115: bez masky
	// nedokáže analyzátor odvodiť horný medz a hlási pretečenie). Výstup je
	// totožný — byte(x) aj tak zahodí všetko okolo spodného bajta.
	b[0] = byte((ms >> 40) & 0xff)
	b[1] = byte((ms >> 32) & 0xff)
	b[2] = byte((ms >> 24) & 0xff)
	b[3] = byte((ms >> 16) & 0xff)
	b[4] = byte((ms >> 8) & 0xff)
	b[5] = byte(ms & 0xff)
	b[6] = (b[6] & 0x0f) | 0x70 // version 7
	b[8] = (b[8] & 0x3f) | 0x80 // variant RFC 4122/9562
	return pgtype.UUID{Bytes: b, Valid: true}
}

// ParseUUID — kanonický reťazec (s pomlčkami aj bez) → pgtype.UUID.
func ParseUUID(s string) (pgtype.UUID, error) {
	var b [16]byte

	hexStr := make([]byte, 0, 32)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '-' {
			continue
		}
		hexStr = append(hexStr, c)
	}
	if len(hexStr) != 32 {
		return pgtype.UUID{}, fmt.Errorf("store: %q nie je UUID", s)
	}
	if _, err := hex.Decode(b[:], hexStr); err != nil {
		return pgtype.UUID{}, fmt.Errorf("store: %q nie je UUID: %w", s, err)
	}
	return pgtype.UUID{Bytes: b, Valid: true}, nil
}

// MustParseUUID — len pre testy a konštanty (panic pri neplatnom vstupe).
func MustParseUUID(s string) pgtype.UUID {
	u, err := ParseUUID(s)
	if err != nil {
		panic(err)
	}
	return u
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
