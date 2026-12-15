package app

import (
	"fmt"
	"sync"
	"testing"
)

// X5: Graph calls read the token while a refresh or adoption rotates it.
// Every read must happen under tokenStatesMu (run with -race).
func TestTokenHolderRace(t *testing.T) {
	newTestDB(t)
	tokenStatesMu.Lock()
	prev := tokenStates
	tokenStates = map[string]*TokenState{}
	tokenStatesMu.Unlock()
	t.Cleanup(func() {
		tokenStatesMu.Lock()
		tokenStates = prev
		tokenStatesMu.Unlock()
	})
	ctx := TokenAccountCtx{Key: "race-acct", TokenKey: "IG_TOKEN_RACE", Login: LoginInstagram}
	applyToken("IGAAinitial", nowMs(), false, ctx)

	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(2)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				applyToken(fmt.Sprintf("IGAAtoken-%d-%d", w, i), nowMs(), false, ctx)
				setLastRefreshed(nowMs(), nil, ctx)
				setVaultOk(i%2 == 0, ctx)
				setPendingWrite(i%3 == 0, ctx)
			}
		}(w)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if currentIgAccessToken(ctx) == "" {
					t.Error("token read as empty during rotation")
					return
				}
				st := tokenState(ctx)
				_ = st.LastRefreshedAtMs
				_ = tokenAgeDays(ctx, nowMs())
				_ = hasIgToken(ctx)
			}
		}()
	}
	wg.Wait()
}
