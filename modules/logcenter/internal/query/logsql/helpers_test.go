package logsql

import "fmt"

// ParseFilter 只解析过滤部分（不带管道），测试里用。
func ParseFilter(s string, now int64) (*And, error) {
	q, err := Parse(s, now)
	if err != nil {
		return nil, err
	}
	if len(q.Pipes) > 0 {
		return nil, fmt.Errorf("这里只能写过滤条件，不能带管道")
	}
	return q.Filter, nil
}
