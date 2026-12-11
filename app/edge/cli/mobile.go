// 本文件实现移动端配对、已授权设备管理与 2FA TOTP 验证器子命令族（agora mobile ...）。
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/phantom5099/AgentAgora/app/domain/mobile"
)

// cmdMobile 分发 `agora mobile` 子命令组（status、pair、list、revoke 与 totp 2FA 管理）。
func cmdMobile(ctx context.Context, args []string, hooks Hooks) error {
	if len(args) == 0 {
		return errors.New("usage: agora mobile <status|pair|list|revoke|totp> [flags]")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "status":
		return cmdMobileStatus(ctx, rest, hooks)
	case "pair":
		return cmdMobilePair(ctx, rest, hooks)
	case "list":
		return cmdMobileList(ctx, rest, hooks)
	case "revoke":
		return cmdMobileRevoke(ctx, rest, hooks)
	case "totp":
		return cmdMobileTOTP(ctx, rest, hooks)
	default:
		return fmt.Errorf("unknown mobile subcommand %q (expected status|pair|list|revoke|totp)", sub)
	}
}

// connectRunningMobile 仅连接已运行的本地守护进程（不触发静默拉起），用于移动端状态与设备管理。
func connectRunningMobile(ctx context.Context, cm *commonOpts, hooks Hooks) (Daemon, error) {
	dir, err := cm.resolveDataDir()
	if err != nil {
		return nil, err
	}
	return hooks.discoverDaemon(ctx, dir, cm.url)
}

// cmdMobileStatus 实现 `agora mobile status`，展示移动端监听入口状态、设备数、2FA 配置与候选地址。
func cmdMobileStatus(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("mobile status", flag.ContinueOnError)
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	d, err := connectRunningMobile(ctx, cm, hooks)
	if err != nil {
		return err
	}
	st, err := d.MobileStatus(ctx)
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(st)
	}
	if st.Enabled {
		fmt.Printf("Mobile surface: ENABLED (%s)\n", st.ListenAddr)
	} else {
		fmt.Println("Mobile surface: DISABLED (start with `agora serve --mobile-listen 127.0.0.1:4319`)")
	}
	fmt.Printf("Active devices: %d | 2FA TOTP: %v", st.ActiveSessions, st.TOTPEnabled)
	if st.TOTPEnabled {
		fmt.Printf(" (account=%s, allow_summon=%v)", st.TOTPAccount, st.TOTPAllowSummon)
	}
	fmt.Println()
	if len(st.SuggestedURLs) > 0 {
		fmt.Printf("Suggested LAN/overlay URLs: %s\n", strings.Join(st.SuggestedURLs, ", "))
	}
	return nil
}

// cmdMobilePair 实现 `agora mobile pair`，在本机控制面签发一次性配对码与可选完整扫码链接。
func cmdMobilePair(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("mobile pair", flag.ContinueOnError)
	labelFlag := fs.String("label", "我的手机", "Device label")
	allowSummonFlag := fs.Bool("allow-summon", true, "Allow this mobile device to summon local agents")
	baseURLFlag := fs.String("base-url", "", "Optional mobile access URL (e.g. https://host.ts.net or http://192.168.x.x:4319)")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	d, err := connectRunningMobile(ctx, cm, hooks)
	if err != nil {
		return err
	}
	allow := *allowSummonFlag
	resp, err := d.MobileCreatePair(ctx, mobile.CreatePairRequest{
		Label:       *labelFlag,
		AllowSummon: &allow,
		BaseURL:     *baseURLFlag,
	})
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(resp)
	}
	fmt.Printf("One-time pair code: %s (expires %s)\n", resp.Code, resp.ExpiresAt.Local().Format("15:04:05"))
	fmt.Printf("Device label: %s | allow_summon=%v\n", resp.Label, resp.AllowSummon)
	if resp.PairURL != "" {
		fmt.Printf("Pair URL: %s\n", resp.PairURL)
	}
	return nil
}

// cmdMobileList 实现 `agora mobile list`，输出当前全部有效已配对移动设备的审计表格。
func cmdMobileList(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("mobile list", flag.ContinueOnError)
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	d, err := connectRunningMobile(ctx, cm, hooks)
	if err != nil {
		return err
	}
	resp, err := d.MobileListSessions(ctx)
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(resp)
	}
	if len(resp.Sessions) == 0 {
		fmt.Println("No paired mobile devices.")
		return nil
	}
	for _, s := range resp.Sessions {
		fmt.Printf("%-12s %-18s method=%-9s summon=%-5v last_seen=%s expires=%s\n",
			s.ID.String(), s.Label, s.AuthMethod, s.AllowSummon,
			s.LastSeenAt.Local().Format("2006-01-02 15:04"),
			s.ExpiresAt.Local().Format("2006-01-02"))
	}
	return nil
}

// cmdMobileRevoke 实现 `agora mobile revoke`，支持按已铅封设备 ID 或 --all 吊销移动设备会话。
func cmdMobileRevoke(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("mobile revoke", flag.ContinueOnError)
	allFlag := fs.Bool("all", false, "Revoke all paired mobile devices")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*allFlag && fs.NArg() == 0 {
		return errors.New("usage: agora mobile revoke <session-id> | --all")
	}
	if !*allFlag {
		sid, err := mobile.ParseSessionID(fs.Arg(0))
		if err != nil {
			return err
		}
		d, err := connectRunningMobile(ctx, cm, hooks)
		if err != nil {
			return err
		}
		if err := d.MobileRevokeSession(ctx, sid); err != nil {
			return err
		}
		if cm.jsonOut {
			return encodeJSON(map[string]any{"revoked": true, "id": sid})
		}
		fmt.Printf("Revoked mobile device %s.\n", sid)
		return nil
	}
	d, err := connectRunningMobile(ctx, cm, hooks)
	if err != nil {
		return err
	}
	count, err := d.MobileRevokeAllSessions(ctx)
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(map[string]any{"revoked_count": count})
	}
	fmt.Printf("Revoked %d mobile device(s).\n", count)
	return nil
}

// cmdMobileTOTP 分发 `agora mobile totp` 子命令（status、setup、confirm 与 disable）。
func cmdMobileTOTP(ctx context.Context, args []string, hooks Hooks) error {
	if len(args) == 0 {
		return errors.New("usage: agora mobile totp <status|setup|confirm|disable> [flags]")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "status":
		fs := flag.NewFlagSet("mobile totp status", flag.ContinueOnError)
		cm := bindCommon(fs, true)
		if err := fs.Parse(rest); err != nil {
			return err
		}
		d, err := connectRunningMobile(ctx, cm, hooks)
		if err != nil {
			return err
		}
		st, err := d.MobileTOTPStatus(ctx)
		if err != nil {
			return err
		}
		if cm.jsonOut {
			return encodeJSON(st)
		}
		if !st.Enabled {
			fmt.Println("2FA TOTP: DISABLED")
			return nil
		}
		fmt.Printf("2FA TOTP: ENABLED (account=%s, allow_summon=%v)\n", st.Account, st.AllowSummon)
		return nil
	case "setup":
		fs := flag.NewFlagSet("mobile totp setup", flag.ContinueOnError)
		accountFlag := fs.String("account", "", "Optional account label shown in authenticator app")
		cm := bindCommon(fs, true)
		if err := fs.Parse(rest); err != nil {
			return err
		}
		d, err := connectRunningMobile(ctx, cm, hooks)
		if err != nil {
			return err
		}
		resp, err := d.MobileTOTPSetup(ctx, mobile.TOTPSetupRequest{Account: *accountFlag})
		if err != nil {
			return err
		}
		if cm.jsonOut {
			return encodeJSON(resp)
		}
		fmt.Printf("2FA TOTP pending setup (expires %s)\n", resp.ExpiresAt.Local().Format("15:04:05"))
		fmt.Printf("Manual secret (Base32): %s\n", resp.Secret)
		fmt.Printf("OTPAuth URI: %s\n", resp.OTPAuthURI)
		fmt.Println("Add this secret in your authenticator app, then run: agora mobile totp confirm --code <6-digits>")
		return nil
	case "confirm":
		fs := flag.NewFlagSet("mobile totp confirm", flag.ContinueOnError)
		codeFlag := fs.String("code", "", "6-digit TOTP code from authenticator app")
		allowSummonFlag := fs.Bool("allow-summon", true, "Allow 2FA-authenticated sessions to summon local agents")
		cm := bindCommon(fs, true)
		if err := fs.Parse(rest); err != nil {
			return err
		}
		code := strings.TrimSpace(*codeFlag)
		if code == "" && fs.NArg() > 0 {
			code = strings.TrimSpace(fs.Arg(0))
		}
		if code == "" {
			return errors.New("usage: agora mobile totp confirm --code <6-digits> [--allow-summon=true]")
		}
		d, err := connectRunningMobile(ctx, cm, hooks)
		if err != nil {
			return err
		}
		allow := *allowSummonFlag
		resp, err := d.MobileTOTPConfirm(ctx, mobile.TOTPConfirmRequest{
			Code:        code,
			AllowSummon: &allow,
		})
		if err != nil {
			return err
		}
		if cm.jsonOut {
			return encodeJSON(resp)
		}
		fmt.Printf("2FA TOTP enabled (account=%s, allow_summon=%v).\n", resp.Account, resp.AllowSummon)
		return nil
	case "disable":
		fs := flag.NewFlagSet("mobile totp disable", flag.ContinueOnError)
		cm := bindCommon(fs, true)
		if err := fs.Parse(rest); err != nil {
			return err
		}
		d, err := connectRunningMobile(ctx, cm, hooks)
		if err != nil {
			return err
		}
		resp, err := d.MobileTOTPDisable(ctx)
		if err != nil {
			return err
		}
		if cm.jsonOut {
			return encodeJSON(resp)
		}
		fmt.Println("2FA TOTP disabled.")
		return nil
	default:
		return fmt.Errorf("unknown mobile totp subcommand %q (expected status|setup|confirm|disable)", sub)
	}
}
