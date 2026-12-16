### fix(auto-ping): recognize MiniMax Code M Plan resets on desktop leases

- Expose M Plan interval and weekly windows as percentage rows, including exhausted windows. Only provider-reported end times qualify for reset rules. Credits and undated allowances remain display-only (decolua/9router@85bc33ce).
- Reactive usage borrows a desktop lease for tokenless MiniMax Code accounts without persisting the token or replacing existing credentials (decolua/9router@85d73bd6).
- Offline regressions reproduce the empty picker and failed lease read before the fix. Mocked account and plan responses now verify reset keys, timestamps, remaining percentages and unchanged stored credentials.
