package tencentenv

// SCFRegion describes a Tencent Cloud SCF region supported by MooX.
type SCFRegion struct {
	Code string
	Name string
	Tag  string
}

var scfRegions = []SCFRegion{
	{Code: "ap-beijing", Name: "北京", Tag: "国内"},
	{Code: "ap-chengdu", Name: "成都", Tag: "国内"},
	{Code: "ap-chongqing", Name: "重庆", Tag: "国内"},
	{Code: "ap-guangzhou", Name: "广州", Tag: "国内"},
	{Code: "ap-nanjing", Name: "南京", Tag: "国内"},
	{Code: "ap-shanghai", Name: "上海", Tag: "国内"},
	{Code: "ap-shanghai-fsi", Name: "上海金融", Tag: "国内"},
	{Code: "ap-shenzhen-fsi", Name: "深圳金融", Tag: "国内"},
	{Code: "ap-hongkong", Name: "中国香港", Tag: "境外"},
	{Code: "na-ashburn", Name: "弗吉尼亚", Tag: "境外"},
	{Code: "na-siliconvalley", Name: "硅谷", Tag: "境外"},
	{Code: "eu-frankfurt", Name: "法兰克福", Tag: "境外"},
	{Code: "ap-singapore", Name: "新加坡", Tag: "境外"},
	{Code: "ap-bangkok", Name: "曼谷", Tag: "境外"},
	{Code: "ap-jakarta", Name: "雅加达", Tag: "境外"},
	{Code: "sa-saopaulo", Name: "圣保罗", Tag: "境外"},
	{Code: "ap-tokyo", Name: "东京", Tag: "境外"},
	{Code: "ap-seoul", Name: "首尔", Tag: "境外"},
}

// SCFRegions returns a copy of the ordered supported-region catalog.
func SCFRegions() []SCFRegion {
	regions := make([]SCFRegion, len(scfRegions))
	copy(regions, scfRegions)
	return regions
}

// mainlandOnlyRegions 是不在云函数地域表里、但同样在中国大陆的腾讯云地域（金融专区等）。
var mainlandOnlyRegions = map[string]bool{"ap-beijing-fsi": true, "ap-qingyuan": true}

// IsMainlandRegion 报告腾讯云地域是否在中国大陆：云函数地域表里标为“国内”的，以及 mainlandOnlyRegions。
// 不认识的地域按不在大陆处理（只用于拦下明显放错地方的配置）。
func IsMainlandRegion(code string) bool {
	if mainlandOnlyRegions[code] {
		return true
	}
	for _, region := range scfRegions {
		if region.Code == code {
			return region.Tag == "国内"
		}
	}
	return false
}

// RegionName 返回地域的中文名，不认识时原样返回代码。
func RegionName(code string) string {
	for _, region := range scfRegions {
		if region.Code == code {
			return region.Name
		}
	}
	return code
}

// IsSCFRegion reports whether code is in MooX's supported SCF catalog.
func IsSCFRegion(code string) bool {
	for _, region := range scfRegions {
		if region.Code == code {
			return true
		}
	}
	return false
}
