package command

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mooyang-code/moox/modules/cli/internal/configinit"
)

// stdinIsTerminal 与 readHiddenInput 在测试里替换掉，免得要一个真终端。
// 两者都认 cmd.InOrStdin()：判断的和读的必须是同一个输入，否则调用方用 SetIn 传了流、而宿主的
// os.Stdin 又是终端时，会去终端上等输入。
var (
	stdinIsTerminal = isTerminalInput
	readHiddenInput = readHiddenInputFrom
)

// terminalFd 取出输入对应的终端描述符；输入不是终端（管道、文件、内存里的流）时返回 false。
func terminalFd(in io.Reader) (int, bool) {
	file, ok := in.(*os.File)
	if !ok {
		return 0, false
	}
	fd := int(file.Fd())
	return fd, term.IsTerminal(fd)
}

func isTerminalInput(in io.Reader) bool {
	_, ok := terminalFd(in)
	return ok
}

// readHiddenInputFrom 从终端读一行，输入期间不回显。
func readHiddenInputFrom(in io.Reader) (string, error) {
	fd, ok := terminalFd(in)
	if !ok {
		return "", errors.New("标准输入不是终端，读不了隐藏输入")
	}
	value, err := term.ReadPassword(fd)
	return string(value), err
}

// readSetValue 在命令行上只写了 表名.键 时读新值：在终端上提示一行并隐藏输入（秘密值不回显、不进 shell 历史）；
// 标准输入是管道或文件时，整段内容就是新值，只去掉结尾的换行。
func readSetValue(cmd *cobra.Command, target string) (string, error) {
	var value string
	if stdinIsTerminal(cmd.InOrStdin()) {
		fmt.Fprintf(cmd.ErrOrStderr(), "请输入 %s 的新值（不回显）：", target)
		read, err := readHiddenInput(cmd.InOrStdin())
		fmt.Fprintln(cmd.ErrOrStderr())
		if err != nil {
			return "", fmt.Errorf("读取新值失败：%w", err)
		}
		value = read
	} else {
		data, err := io.ReadAll(cmd.InOrStdin())
		if err != nil {
			return "", fmt.Errorf("从标准输入读新值失败：%w", err)
		}
		value = strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	}
	if value == "" {
		// 粘贴失败只按了回车、不是终端时标准输入是空的（Agent 的 shell、定时任务），都别把原值悄悄清空。
		return "", fmt.Errorf("没有读到新值，没有改动；确实要清空就写成 %s=", target)
	}
	return value, nil
}

func newConfigGetCommand() *cobra.Command {
	var file string
	var reveal bool
	cmd := &cobra.Command{
		Use:   "get [路径]",
		Short: "读取 moox.toml 或 moox.secrets.toml 里的配置（--file 指定哪一份，密钥类默认打码）",
		Long: `按路径输出 moox.toml（明文）或 moox.secrets.toml（在本机解密）里对应的值（JSON），--file 指定读哪一份，默认 ./moox.toml。
路径用点号分隔，例如 hosts.storage、storage_retention.defaults.5m、deployments.control.0（数组用序号）；不写路径输出整份。
password、secret、token、private_key 等密钥类的值显示为 ***，加 --reveal 才输出明文：只在确实需要时用，不要把明文贴进对话、日志或文档。`,
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			target := ""
			if len(args) == 1 {
				target = args[0]
			}
			value, err := configinit.GetConfig(file, target, reveal, nil)
			if err != nil {
				return err
			}
			return writeSetupJSON(cmd, value)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "moox.toml 或 moox.secrets.toml 的路径")
	cmd.Flags().BoolVar(&reveal, "reveal", false, "输出密钥类的明文")
	return cmd
}

func newConfigSetCommand() *cobra.Command {
	var file string
	var yes bool
	cmd := &cobra.Command{
		Use:   "set 表名.键[=值]",
		Short: "修改 moox.toml 或 moox.secrets.toml 里一个已有的单值配置（默认只预览）",
		Long: `只改指定的一个已有单值键，注释和其余内容原样保留，按这份文件的格式校验后才写回；--file 指定改哪一份，默认 ./moox.toml。
写法：表名.键=值，例如 hosts.storage.label=存储机、storage_retention.defaults.5m=240d，秘密文件里的 admin.username=ops；根部的键直接写键名。
秘密值不要写在命令行上（会进 shell 历史）：只写 表名.键，在终端上会提示输入并且不回显，例如 config set --file ./moox.secrets.toml admin.password；
值从别的命令来时也只写 表名.键，整段标准输入就是新值（去掉结尾的换行），例如 <取秘密的命令> | moox-cli config set --file ./moox.secrets.toml admin.password --yes；
读到的新值是空的就报错不写回（粘贴失败不会把原值清掉），确实要清空就写成 表名.键= 。
新值按原来那个值的类型写入：原来是数字、布尔就写成数字、布尔，对不上就报错；原来是字符串就加引号，首尾空格原样保留。
数组、数组表（[[...]]）、不存在的表或键不能用它改：moox.toml 是明文，直接编辑它；秘密文件是加密的，改名备份后用 config init 重新生成（它不覆盖已存在的文件），或者自己写一份明文的再 config encrypt。
默认只预览；加 --yes 才写回：原文件备份为 <文件名>.bak-<时间>，moox.toml 写回明文，秘密文件重新加密。
输出不含配置值；秘密文件的报错也不含值（moox.toml 是明文、不放秘密，它的格式校验会把不合法的新值原样带出来）。`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			target, value, ok := strings.Cut(args[0], "=")
			target = strings.TrimSpace(target)
			if !ok {
				var err error
				if value, err = readSetValue(cmd, target); err != nil {
					return err
				}
			}
			report, err := configinit.SetConfig(file, target, value, yes, nil, nil)
			if err != nil {
				return err
			}
			return writeSetupJSON(cmd, report)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "moox.toml 或 moox.secrets.toml 的路径")
	cmd.Flags().BoolVar(&yes, "yes", false, "校验通过后写回（备份原文件；秘密文件重新加密）")
	return cmd
}

func newConfigUnsetCommand() *cobra.Command {
	var file string
	var yes bool
	cmd := &cobra.Command{
		Use:   "unset 表名.键 [更多路径...]",
		Short: "删掉 moox.toml 或 moox.secrets.toml 里若干已有的单值配置（默认只预览）",
		Long: `删掉列出的那几个已有单值键，只动那几行，注释与其余内容原样保留；--file 指定改哪一份，默认 ./moox.toml。
写法：表名.键，例如 storage_retention.spaces.stockus.30m（删掉后按 defaults 的保留期）；根部的键直接写键名，不带值。
一次可以写多个路径，它们一起删、删完只校验一次：一组已取消的字段只删一半时配置往往仍然过不了校验，分几次删就谁也写不回去。
不存在的表或键、数组、数组表（[[...]]）、多行值都会报错，不会静默跳过。
默认只预览；加 --yes 才写回：原文件备份为 <文件名>.bak-<时间>，moox.toml 写回明文，秘密文件重新加密。输出里不含任何配置值。`,
		Args:         cobra.MinimumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			report, err := configinit.UnsetConfig(file, args, yes, nil, nil)
			if err != nil {
				return err
			}
			return writeSetupJSON(cmd, report)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "moox.toml 或 moox.secrets.toml 的路径")
	cmd.Flags().BoolVar(&yes, "yes", false, "校验通过后写回（备份原文件；秘密文件重新加密）")
	return cmd
}
