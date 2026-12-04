package storage

import (
	"math"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
)

func TestTokensHanBigrams(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"error timeout", []string{"error", "timeout"}},
		// VictoriaLogs 把连续汉字当成一个词，另外收录相邻两字组合
		{"storage view 跟随应用行变更 条目=1", []string{"storage", "view", "跟随应用行变更", "条目", "1",
			"跟随", "随应", "应用", "用行", "行变", "变更"}},
		// 单个汉字没有两字组合；被非汉字隔开的汉字不组合
		{"超 时", []string{"超", "时"}},
		{"交易a关注", []string{"交易a关注", "交易", "关注"}},
		// “〇”不是字母，不在分词结果里，但属于汉字，两字组合照样收录
		{"二〇二六", []string{"二", "二六", "二〇", "〇二"}},
		// 重复的两字组合只收一次
		{"失败失败", []string{"失败失败", "失败", "败失"}},
	}
	for _, c := range cases {
		got := Tokens(c.in)
		if !reflect.DeepEqual(got, c.want) {
			t.Fatalf("Tokens(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
	if got := HanBigrams("关注项 scan 扫描失败"); !reflect.DeepEqual(got, []string{"关注", "注项", "扫描", "描失", "失败"}) {
		t.Fatalf("HanBigrams 结果不对：%q", got)
	}
	if got := HanBigrams("abc 超"); got != nil {
		t.Fatalf("单个汉字不应有两字组合：%q", got)
	}
}

// 任取消息里的一段子串，它的两字组合都必须在消息的词里，否则按子串查会漏。
func TestHanBigramsOfSubstringAreInTokens(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	alphabet := []rune("跟随应用行变更周期就绪交易关注项扫描失败〇一二 =_-:abcXYZ019\t（）")
	for range 2000 {
		n := 1 + rng.IntN(40)
		msg := make([]rune, n)
		for i := range msg {
			msg[i] = alphabet[rng.IntN(len(alphabet))]
		}
		s := string(msg)
		set := map[string]bool{}
		for _, tok := range Tokens(s) {
			set[tok] = true
		}
		i := rng.IntN(n)
		j := i + rng.IntN(n-i) + 1
		sub := string(msg[i:j])
		for _, bg := range HanBigrams(sub) {
			if !set[bg] {
				t.Fatalf("子串 %q 的两字组合 %q 不在消息 %q 的词里", sub, bg, s)
			}
		}
	}
}

// 10 万个随机词零漏判；不在里面的 10 万个词，误判率与 16 位/词、6 个哈希的理论值相符（约 0.093%）。
func TestBloomFilterRandomWords(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	const n = 100000
	randomWord := func() string {
		var b strings.Builder
		l := 3 + rng.IntN(12)
		for range l {
			if rng.IntN(4) == 0 {
				b.WriteRune(rune(0x4e00 + rng.IntN(0x5000)))
			} else {
				b.WriteByte(byte('a' + rng.IntN(26)))
			}
		}
		return b.String()
	}
	seen := map[string]bool{}
	words := make([]string, 0, n)
	for len(words) < n {
		w := randomWord()
		if !seen[w] {
			seen[w] = true
			words = append(words, w)
		}
	}
	data := bloomFilterMarshalTokens(nil, words)
	var bf bloomFilter
	if err := bf.unmarshal(data); err != nil {
		t.Fatal(err)
	}
	for _, w := range words {
		if !bf.containsAll(appendTokensHashes(nil, []string{w})) {
			t.Fatalf("漏判：%q", w)
		}
	}
	falsePositives, checked := 0, 0
	for checked < n {
		w := randomWord()
		if seen[w] {
			continue
		}
		checked++
		if bf.containsAll(appendTokensHashes(nil, []string{w})) {
			falsePositives++
		}
	}
	p := float64(falsePositives) / float64(checked)
	theory := math.Pow(1-math.Exp(-float64(bloomFilterHashesCount)/float64(bloomFilterBitsPerItem)), bloomFilterHashesCount)
	t.Logf("误判率 %.5f，理论值 %.5f", p, theory)
	if p > 0.0011 {
		t.Fatalf("误判率 %.5f 超过 0.0011（理论值 %.5f）", p, theory)
	}
}
