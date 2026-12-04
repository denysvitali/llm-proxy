package server

func (s *Server) minimaxCodeLogin() deviceLoginFlow {
	return deviceLoginFlow{
		account: "MiniMax Code",
		present: s.accounts.MiniMaxCode != nil,
		startPage: `<!doctype html><html><head><meta name="viewport" content="width=device-width,initial-scale=1"><title>Sign in to MiniMax Code</title><style>
body{font:16px system-ui,sans-serif;background:#f5f7fb;color:#182230;margin:0}.wrap{max-width:560px;margin:10vh auto;padding:24px}.card{background:white;border:1px solid #dfe4ec;border-radius:18px;padding:32px}h1{margin:0 0 12px;font-size:28px}p{line-height:1.55;color:#526174}.btn{display:inline-block;border:0;border-radius:10px;background:#111827;color:white;padding:12px 18px;font-size:16px;cursor:pointer}.muted{color:#68778b;font-size:14px}</style></head><body><main class="wrap"><section class="card"><h1>Sign in to MiniMax Code</h1><p>Connect your MiniMax account with a one-time device code. The proxy stores the session locally and refreshes it when needed.</p><form method="post"><button class="btn" type="submit">Sign in with MiniMax</button></form><p class="muted"><a href="/">Back to dashboard</a></p></section></main></body></html>`,
		waitingPage: `<!doctype html><html><head><meta name="viewport" content="width=device-width,initial-scale=1"><title>Signing in to MiniMax Code</title><style>body{font:16px system-ui,sans-serif;background:#f5f7fb;color:#182230;margin:0}.wrap{max-width:560px;margin:10vh auto;padding:24px}.card{background:white;border:1px solid #dfe4ec;border-radius:18px;padding:32px}h1{margin:0 0 12px}.log{margin-top:20px;padding:14px;background:#f2f5f9;border-radius:10px;line-height:1.7;overflow-wrap:anywhere}a{color:#1769e0}.ok{color:#117a54}.err{color:#b42318}</style></head><body><main class="wrap"><section class="card"><h1>Waiting for MiniMax authorization</h1><p>Keep this page open while you approve the sign-in.</p><div class="log">`,
		login:       s.accounts.MiniMaxCode.LoginDevice,
		readyPage:   `<p class="ok">Sign-in successful. MiniMax Code is ready.</p><p><a href="/">Open dashboard</a></p>`,
		// The new session may belong to a different account.
		onSuccess: s.minimaxUsage.invalidate,
	}
}
