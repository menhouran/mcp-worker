package mcpserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// 429 带可接受的等待时长时，等待后原样重发一次请求体。
func TestFetchOKTextRetries429AfterWait(t *testing.T) {
	calls := 0
	secondBody := ""
	doer := stubDoer{fn: func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return jsonResp(429, `{"retry_after_seconds":0.01}`), nil
		}
		b, _ := io.ReadAll(req.Body)
		secondBody = string(b)
		return jsonResp(200, `{"ok":true}`), nil
	}}
	got, err := fetchOKText(context.Background(), doer, "https://x",
		jsonPost(map[string]any{"q": "1"}, nil), 1000)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if calls != 2 {
		t.Fatalf("应等待后重试 1 次，实际调用 %d 次", calls)
	}
	if !strings.Contains(got, `"ok":true`) {
		t.Errorf("应返回第二次响应: %s", got)
	}
	if !strings.Contains(secondBody, `"q":"1"`) {
		t.Errorf("重试必须带原请求体: %q", secondBody)
	}
}

// 等待超过本层上限时不等待，直接把带秒数的错误交给调用方。
func TestFetchOKTextGivesUpOnLongRetryAfter(t *testing.T) {
	calls := 0
	doer := stubDoer{fn: func(req *http.Request) (*http.Response, error) {
		calls++
		resp := jsonResp(429, `{"error":"rate limited"}`)
		resp.Header.Set("Retry-After", "60")
		return resp, nil
	}}
	_, err := fetchOKText(context.Background(), doer, "https://x",
		jsonPost(map[string]any{"q": "1"}, nil), 1000)
	if err == nil {
		t.Fatal("应返回 429 错误")
	}
	if calls != 1 {
		t.Fatalf("长等待不该重试，实际调用 %d 次", calls)
	}
	if !strings.Contains(err.Error(), "60 秒") {
		t.Errorf("错误应带等待秒数: %v", err)
	}
}

// 失败重试必须切换到本轮未失败过的 key，不得重复命中同一个。
func TestKeyRetryNeverRepeatsFailedKey(t *testing.T) {
	env := envMap(map[string]string{"K_1": "a", "K_2": "b", "K_3": "c"})
	var seen []string
	_, err := keyRetry(env, "K", 5, func(key string) (any, error) {
		seen = append(seen, key)
		return nil, errors.New("429")
	})
	if err == nil {
		t.Fatal("全部失败时应返回错误")
	}
	if len(seen) != 3 {
		t.Fatalf("池内 3 把应只尝试 3 次，实际 %d 次: %v", len(seen), seen)
	}
	uniq := map[string]bool{}
	for _, k := range seen {
		uniq[k] = true
	}
	if len(uniq) != 3 {
		t.Fatalf("重试复用了已失败的 key: %v", seen)
	}
}

// 首个 key 失败后应切换到下一个并成功；总调用次数为 2。
func TestKeyRetrySwitchesOnFailure(t *testing.T) {
	env := envMap(map[string]string{"K_1": "a", "K_2": "b"})
	calls := 0
	v, err := keyRetry(env, "K", 3, func(key string) (any, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("429")
		}
		return "ok-" + key, nil
	})
	if err != nil {
		t.Fatalf("第二次应成功: %v", err)
	}
	if calls != 2 {
		t.Fatalf("期望 2 次调用，实际 %d", calls)
	}
	if v == nil {
		t.Fatal("应返回成功值")
	}
}

// 池中只有 1 个 key 时，失败后不得重复尝试同一个（避免重复计费）。
func TestKeyRetrySingleKeyStopsAfterOneAttempt(t *testing.T) {
	env := envMap(map[string]string{"K_1": "only"})
	calls := 0
	_, err := keyRetry(env, "K", 3, func(key string) (any, error) {
		calls++
		return nil, errors.New("402")
	})
	if err == nil {
		t.Fatal("应返回上游错误")
	}
	if calls != 1 {
		t.Fatalf("单 key 池只应调用 1 次，实际 %d", calls)
	}
}

// attempts<=0 表示扫完整个池子。多把独立账号 key 的情况：
// 限流风暴下前 3 把同时 429 时，池里另外 3 把未被使用。
func TestKeyRetryZeroAttemptsSweepsWholePool(t *testing.T) {
	env := envMap(map[string]string{
		"K_1": "a", "K_2": "b", "K_3": "c", "K_4": "d", "K_5": "e", "K_6": "f",
	})
	calls := 0
	_, err := keyRetry(env, "K", 0, func(key string) (any, error) {
		calls++
		return nil, errors.New("429")
	})
	if err == nil {
		t.Fatal("全部失败时应返回错误")
	}
	if calls != 6 {
		t.Fatalf("attempts=0 应扫完 6 把，实际 %d 次", calls)
	}
}

// 400/404/422 是请求本身的问题，换 key 只会再烧一次额度，必须立刻停。
func TestKeyRetryStopsOnNonRetryableStatus(t *testing.T) {
	env := envMap(map[string]string{"K_1": "a", "K_2": "b", "K_3": "c"})
	calls := 0
	_, err := keyRetry(env, "K", 0, func(key string) (any, error) {
		calls++
		return nil, &upstreamHTTPError{Status: 404, Detail: "（页面不存在）"}
	})
	if err == nil {
		t.Fatal("应返回上游错误")
	}
	if calls != 1 {
		t.Fatalf("404 换 key 无意义，应只试 1 次，实际 %d 次", calls)
	}
}

// 顺序轮转：连续调用必须将负载分摊到池中每个 key，而不是随机反复命中同一个。
// 随机抽取时，池中存在失效 key 会使相当比例的请求先命中它。
func TestKeyRetryRotatesInOrder(t *testing.T) {
	env := envMap(map[string]string{"ROT_1": "a", "ROT_2": "b", "ROT_3": "c"})
	var seen []string
	for i := 0; i < 6; i++ {
		if _, err := keyRetry(env, "ROT", 1, func(key string) (any, error) {
			seen = append(seen, key)
			return "ok", nil
		}); err != nil {
			t.Fatalf("第 %d 次调用失败: %v", i, err)
		}
	}
	want := []string{"a", "b", "c", "a", "b", "c"}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("轮转顺序错: 得到 %v, 期望 %v", seen, want)
		}
	}
}

// 402 额度耗尽：错误文案必须说明重试无效、要充值（官方 production 要求）。
func TestUpstreamError402ExplainsRecharge(t *testing.T) {
	e := (&upstreamHTTPError{Status: 402, Detail: "（insufficient_credits）"}).Error()
	if !strings.Contains(e, "402") || !strings.Contains(e, "充值") {
		t.Errorf("402 文案应说明额度耗尽与充值: %s", e)
	}
}

// 池中存在失效 key（401）时，它只消耗自身配额，后续请求不再命中它。
func TestKeyRetrySkipsDeadKey(t *testing.T) {
	env := envMap(map[string]string{"DEAD_1": "dead", "DEAD_2": "live"})
	// 第一次：抽到 dead，401，标记为死 key。
	if _, err := keyRetry(env, "DEAD", 2, func(key string) (any, error) {
		if key == "dead" {
			return nil, &upstreamHTTPError{Status: 401, Detail: "（API key not found）"}
		}
		return "ok", nil
	}); err != nil {
		t.Fatalf("应换到 live 并成功: %v", err)
	}
	if !deadKeys["dead"] {
		t.Fatal("401 的 key 必须被标记为死 key")
	}
	// 之后每次都应直接命中 live，dead 永不再被抽中。
	for i := 0; i < 5; i++ {
		got := ""
		if _, err := keyRetry(env, "DEAD", 1, func(key string) (any, error) {
			got = key
			return "ok", nil
		}); err != nil {
			t.Fatalf("第 %d 次失败: %v", i, err)
		}
		if got != "live" {
			t.Fatalf("死 key 未被跳过: 抽到 %q", got)
		}
	}
	delete(deadKeys, "dead")
}

// 403 同样视为这把 key 本身不行，必须隔离。
func TestKeyRetryMarksForbiddenDead(t *testing.T) {
	env := envMap(map[string]string{"FORB_1": "forbidden"})
	_, err := keyRetry(env, "FORB", 1, func(key string) (any, error) {
		return nil, &upstreamHTTPError{Status: 403, Detail: "（无权限）"}
	})
	if err == nil {
		t.Fatal("应返回上游错误")
	}
	if !deadKeys["forbidden"] {
		t.Fatal("403 的 key 必须被标记为死 key")
	}
	delete(deadKeys, "forbidden")
}

// 400 不是 key 的问题，不得标记为死 key（否则valid key 被永久拉黑）。
func TestKeyRetryDoesNotMarkBadRequestDead(t *testing.T) {
	env := envMap(map[string]string{"BADREQ_1": "good"})
	_, err := keyRetry(env, "BADREQ", 1, func(key string) (any, error) {
		return nil, &upstreamHTTPError{Status: 400, Detail: "（参数错）"}
	})
	if err == nil {
		t.Fatal("应返回上游错误")
	}
	if deadKeys["good"] {
		t.Fatal("400 不该把 key 标记为死 key")
	}
}

// 并发调用下轮转游标不得竞态：N 个 goroutine 同时取 key，
// 池里每把被取到的次数必须均匀（差值不超过 1）。
func TestKeyRetryConcurrentRotation(t *testing.T) {
	env := envMap(map[string]string{"CONC_1": "a", "CONC_2": "b", "CONC_3": "c", "CONC_4": "d"})
	const goroutines = 40
	counts := map[string]int{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = keyRetry(env, "CONC", 1, func(key string) (any, error) {
				mu.Lock()
				counts[key]++
				mu.Unlock()
				return "ok", nil
			})
		}()
	}
	wg.Wait()
	if len(counts) != 4 {
		t.Fatalf("4 把 key 应各被抽到，实际分布 %v", counts)
	}
	min, max := counts["a"], counts["a"]
	for _, v := range counts {
		if v < min {
			min = v
		}
		if v > max {
			max = v
		}
	}
	if max-min > 1 {
		t.Fatalf("并发轮转分布不均: %v", counts)
	}
}
