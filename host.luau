--!strict
-- tern-agy host half: asynchronously checks and builds the `tagy` Go binary
-- into `tern.plugin.data/bin` without blocking Tern's Luau callback budgets,
-- and shares build status + resolved executable paths with window VMs via `tern.kv`.

local IS_WINDOWS = tern.runtime.os == "windows"
local IS_IOS = tern.runtime.os == "ios"
local EXE_SUFFIX = if IS_WINDOWS then ".exe" else ""
local PATH_SEP = if IS_WINDOWS then ";" else ":"

local BIN_DIR = tern.plugin.data .. "/bin"
local SHIM_DIR = tern.plugin.data .. "/shims"
local TAGY_EXE = BIN_DIR .. "/tagy" .. EXE_SUFFIX
local SHIM_AGY_EXE = SHIM_DIR .. "/agy" .. EXE_SUFFIX
local STAMP_FILE = BIN_DIR .. "/build-stamp.txt"

local function fileExistsSafe(p: string): boolean
	if IS_IOS then
		return false
	end
	local ok, exists = pcall(tern.fs.exists, p)
	return ok and exists == true
end

local building = false
local stamping = false
local pendingForceRebuild = false
local unloaded = false
local buildSeq = 0
local cachedTagyPath: string? = if fileExistsSafe(TAGY_EXE) then TAGY_EXE else nil
local cachedShimReady = fileExistsSafe(SHIM_AGY_EXE)
local cachedAgyPath: string? = nil
local cachedAgyVersion: string? = nil
local lastStatusState = if cachedTagyPath ~= nil and cachedShimReady then "ready" else "checking"
local lastStatusDetail = if cachedTagyPath ~= nil and cachedShimReady then "tagy ready" else "Checking tagy build…"
local INHERITED_PATH = tern.getenv("PATH") or tern.getenv("Path") or ""
local INHERITED_NO_SHIM = tern.getenv("TAGY_NO_SHIM") == "1"

-- Generates a collision-free `<ts>-<rand>` suffix for temporary build outputs
-- and `.old.<ts>-<rand>` hot-swap backups on Windows.
local function nextBuildTag(): string
	buildSeq += 1
	local nowVal = tern.now()
	local ts = tostring(math.floor(nowVal))
	local seedMaterial = tostring(nowVal) .. ":" .. tostring(buildSeq) .. ":" .. tostring(math.random(100000, 999999))
	local randHex = string.sub(tern.sha256(seedMaterial), 1, 8)
	return ts .. "-" .. randHex
end

local function isInsidePluginData(p: string): boolean
	local cleanP = string.gsub(p, "\\", "/")
	local cleanData = string.gsub(tern.plugin.data, "\\", "/")
	cleanData = string.gsub(cleanData, "/+$", "")
	local normP = string.lower(cleanP)
	local normData = string.lower(cleanData)
	if normP == normData then
		return true
	end
	return string.sub(normP, 1, #normData + 1) == (normData .. "/")
end

-- Restore last known `agy` executable path from `kv.json` (<0.1ms) so cold-start
-- `spawn` hooks immediately populate `TAGY_AGY_BIN` without scanning PATH on disk.
do
	local okKv, savedState = pcall(tern.kv.get, "build_state")
	if okKv and type(savedState) == "table" and type(savedState.agy) == "string" and savedState.agy ~= "" then
		if not isInsidePluginData(savedState.agy) and fileExistsSafe(savedState.agy) then
			cachedAgyPath = savedState.agy
		end
	end
end

local function probeAgyVersionAsync(agyBin: string?)
	if IS_IOS or unloaded or agyBin == nil or agyBin == "" then
		return
	end
	pcall(function(): boolean
		tern.process.run({ agyBin, "--version" }, { timeout_ms = 5000 }, function(res: ProcessResult)
			if res.status == 0 then
				local ver = string.match(res.stdout or "", "([%d]+%.[%d]+%.[%d]+[%w%-%.]*)")
				if ver ~= nil and ver ~= "" then
					cachedAgyVersion = ver
				end
			end
		end)
		return true
	end)
end

-- Ensures arbitrary process output (such as localized CP936/GBK error text from
-- Windows `cmd.exe` or system tools) is strictly valid UTF-8 before handing it
-- to Tern's Rust `WidgetView` / `tern.kv` bindings, which reject non-UTF-8 Lua
-- byte strings with `a widget view's 'title' is a string`.
local function sanitizeUtf8(raw: string?): string
	if type(raw) ~= "string" or raw == "" then
		return ""
	end
	local s = string.gsub(raw, "\r\n", "\n")
	s = string.gsub(s, "\r", "\n")
	if utf8.len(s) ~= nil then
		return s
	end
	local out: { string } = {}
	local idx = 1
	local n = #s
	while idx <= n do
		local okLen, invalidPos = utf8.len(s, idx, n)
		if okLen ~= nil then
			table.insert(out, string.sub(s, idx, n))
			break
		end
		local badAt = if type(invalidPos) == "number" and invalidPos >= idx then invalidPos else idx
		if badAt > idx then
			table.insert(out, string.sub(s, idx, badAt - 1))
		end
		table.insert(out, "?")
		idx = badAt + 1
	end
	return table.concat(out, "")
end

local function setBuildState(state: string, binPath: string?, agyPath: string?, detail: string?)
	local cleanDetail = sanitizeUtf8(detail)
	lastStatusState = state
	lastStatusDetail = cleanDetail
	cachedTagyPath = binPath
	cachedAgyPath = agyPath
	pcall(tern.kv.set, "build_state", {
		state = state,
		bin = binPath or "",
		agy = agyPath or "",
		detail = cleanDetail,
		updated_ms = math.floor(tern.now()),
	})
	pcall(tern.chrome.refresh)
end

local function isAbsoluteDir(dir: string): boolean
	if dir == "" then
		return false
	end
	if string.sub(dir, 1, 1) == "/" then
		return true
	end
	if IS_WINDOWS then
		if string.match(dir, "^%a:[/\\]") ~= nil or string.sub(dir, 1, 2) == "\\\\" then
			return true
		end
	end
	return false
end

local function splitPathEnv(raw: string): { string }
	local out: { string } = {}
	local pattern = if IS_WINDOWS then "[^;]+" else "[^:]+"
	for entry in string.gmatch(raw, pattern) do
		local cleaned = entry
		if IS_WINDOWS then
			cleaned = string.gsub(cleaned, '^"(.*)"$', "%1")
		end
		if isAbsoluteDir(cleaned) then
			table.insert(out, cleaned)
		end
	end
	return out
end

local function homeDir(): string
	return tern.getenv("HOME") or tern.getenv("USERPROFILE") or ""
end

-- Explicitly probe $PATH plus standard GUI-fallback locations required by Guardrail 3:
-- ~/.local/go/bin, /usr/local/go/bin, ~/go/bin, /opt/homebrew/bin, ~/.local/bin,
-- and common Windows Go / Antigravity installation directories.
local function findExecutableNames(binNames: { string }, envOverrideName: string, extraDirs: { string }, skipPluginData: boolean): string?
	local override = tern.getenv(envOverrideName)
	if override ~= nil and override ~= "" and fileExistsSafe(override) then
		if not (skipPluginData and isInsidePluginData(override)) then
			return override
		end
	end

	local candidates: { string } = {}
	for _, dir in splitPathEnv(tern.getenv("PATH") or "") do
		if not (skipPluginData and isInsidePluginData(dir)) then
			for _, binName in binNames do
				table.insert(candidates, dir .. "/" .. binName)
			end
		end
	end
	for _, dir in extraDirs do
		if dir ~= "" and not (skipPluginData and isInsidePluginData(dir)) then
			for _, binName in binNames do
				table.insert(candidates, dir .. "/" .. binName)
			end
		end
	end

	for _, candidate in candidates do
		if fileExistsSafe(candidate) then
			return candidate
		end
	end
	return nil
end

local function findExecutable(baseName: string, envOverrideName: string, extraDirs: { string }, skipPluginData: boolean): string?
	return findExecutableNames({ baseName .. EXE_SUFFIX }, envOverrideName, extraDirs, skipPluginData)
end

local function readPluginVersion(): string
	local ok, raw = pcall(tern.fs.read, tern.plugin.dir .. "/plugin.toml", 64 * 1024)
	if ok and type(raw) == "string" then
		for line in string.gmatch(raw, "[^\r\n]+") do
			local ver = string.match(line, '^%s*version%s*=%s*"([^"]+)"')
				or string.match(line, "^%s*version%s*=%s*'([^']+)'")
			if ver ~= nil and string.match(ver, "^[%w%.%-%+]+$") ~= nil then
				return ver
			end
		end
	end
	return "0.1.0"
end

local function locateGo(): string?
	local home = homeDir()
	local goroot = tern.getenv("GOROOT") or ""
	local localApp = tern.getenv("LOCALAPPDATA") or ""
	local extras: { string } = {}

	if goroot ~= "" then
		table.insert(extras, goroot .. "/bin")
	end
	if home ~= "" then
		table.insert(extras, home .. "/.local/go/bin")
		table.insert(extras, home .. "/go/bin")
		table.insert(extras, home .. "/.local/bin")
	end
	if IS_WINDOWS then
		table.insert(extras, "C:/Program Files/Go/bin")
		if localApp ~= "" then
			table.insert(extras, localApp .. "/Programs/Go/bin")
		end
	else
		table.insert(extras, "/usr/local/go/bin")
		table.insert(extras, "/opt/homebrew/bin")
		table.insert(extras, "/usr/local/bin")
		table.insert(extras, "/usr/bin")
	end
	return findExecutable("go", "TAGY_GO_BIN", extras, false)
end

local function locateAgy(): string?
	local home = homeDir()
	local localApp = tern.getenv("LOCALAPPDATA") or ""
	local extras: { string } = {}

	if IS_WINDOWS then
		if localApp ~= "" then
			table.insert(extras, localApp .. "/agy/bin")
			table.insert(extras, localApp .. "/Programs/Antigravity/bin")
			table.insert(extras, localApp .. "/Programs/agy/bin")
		end
		if home ~= "" then
			table.insert(extras, home .. "/AppData/Local/agy/bin")
			table.insert(extras, home .. "/.local/bin")
			table.insert(extras, home .. "/go/bin")
		end
	else
		if home ~= "" then
			table.insert(extras, home .. "/.local/bin")
			table.insert(extras, home .. "/.antigravity/bin")
			table.insert(extras, home .. "/go/bin")
			table.insert(extras, home .. "/.local/go/bin")
		end
		table.insert(extras, "/opt/homebrew/bin")
		table.insert(extras, "/usr/local/bin")
		table.insert(extras, "/usr/local/go/bin")
		table.insert(extras, "/usr/bin")
	end
	local names: { string } = if IS_WINDOWS then { "agy.exe", "agy.cmd", "agy.bat" } else { "agy" }
	return findExecutableNames(names, "TAGY_AGY_BIN", extras, true)
end

local function collectGoSources(relDir: string, acc: { string })
	local fullDir = tern.plugin.dir .. "/" .. relDir
	local ok, entries = pcall(tern.fs.list, fullDir)
	if not ok or type(entries) ~= "table" then
		return
	end
	for _, entry in entries do
		local relPath = relDir .. "/" .. entry
		if string.sub(entry, -3) == ".go" and string.sub(entry, -8) ~= "_test.go" then
			table.insert(acc, relPath)
		elseif string.find(entry, ".", 1, true) == nil then
			collectGoSources(relPath, acc)
		end
	end
end

-- Time-sliced incremental SHA-256 stamp computation: reads at most 2 source files
-- per timer slice (<1.5ms/slice) and yields back to the Luau worker event queue
-- between slices so Tern's 50ms `spawn` filter deadline is NEVER starved or skipped!
local function computeSourceStampAsync(onDone: (boolean, string) -> ())
	local okCollect, trackedOrErr = pcall(function(): { string }
		local tracked: { string } = { "plugin.toml", "go.mod", "go.sum" }
		collectGoSources("cmd", tracked)
		collectGoSources("internal", tracked)
		table.sort(tracked)
		return tracked
	end)
	if not okCollect or type(trackedOrErr) ~= "table" then
		onDone(false, tostring(trackedOrErr))
		return
	end

	local tracked = trackedOrErr
	local parts: { string } = { tern.runtime.os, tostring((tern.runtime :: any).arch or "") }
	local idx = 1
	local total = #tracked

	local function step()
		if unloaded then
			onDone(false, "unloaded")
			return
		end
		local sliceEnd = math.min(total, idx + 1)
		local okSlice, sliceErr = pcall(function(): boolean
			while idx <= sliceEnd do
				local rel = tracked[idx]
				idx += 1
				local full = tern.plugin.dir .. "/" .. rel
				if tern.fs.exists(full) then
					local content = tern.fs.read(full, 4 * 1024 * 1024)
					table.insert(parts, rel .. ":" .. tern.sha256(content))
				end
			end
			return true
		end)
		if not okSlice then
			onDone(false, tostring(sliceErr))
			return
		end
		if idx <= total then
			tern.timer(25, step)
			return
		end
		onDone(true, tern.sha256(table.concat(parts, "\n")))
	end

	tern.timer(10, step)
end

local function summarizeBuildFailure(out: string): string
	local lines: { string } = {}
	for line in string.gmatch(out, "[^\r\n]+") do
		local trimmed = string.gsub(line, "^%s+", "")
		if trimmed ~= "" then
			table.insert(lines, trimmed)
			if #lines >= 6 then
				break
			end
		end
	end
	if #lines == 0 then
		return "Unknown go build error"
	end
	return table.concat(lines, "\n")
end

local function resolveCachedAgyPath(): string?
	if cachedAgyPath ~= nil and cachedAgyPath ~= "" and fileExistsSafe(cachedAgyPath) then
		return cachedAgyPath
	end
	local found = locateAgy()
	cachedAgyPath = found
	return found
end

local ensureBinaryAsync: (boolean) -> ()

local function finishBuildCycle()
	building = false
	if not unloaded and pendingForceRebuild then
		pendingForceRebuild = false
		tern.timer(50, function()
			ensureBinaryAsync(true)
		end)
	end
end

local function startGoBuildAsync(currentStamp: string, agyPath: string?)
	local goBin = locateGo()
	if goBin == nil then
		setBuildState(
			"error",
			cachedTagyPath,
			agyPath,
			"Go toolchain (`go`) not found in PATH or standard locations (~/.local/go/bin, /usr/local/go/bin, C:/Program Files/Go/bin)."
		)
		return
	end

	local okMkdir, mkdirErr = pcall(function(): boolean
		tern.fs.mkdir(BIN_DIR)
		tern.fs.mkdir(SHIM_DIR)
		return true
	end)
	if not okMkdir then
		setBuildState("error", cachedTagyPath, agyPath, "Cannot create plugin bin directory: " .. tostring(mkdirErr))
		return
	end

	building = true
	setBuildState("building", cachedTagyPath, agyPath, "Building tagy Go binary…")

	local buildTag = nextBuildTag()
	local tmpBuildExe = BIN_DIR .. "/tagy.next." .. buildTag .. EXE_SUFFIX

	-- On macOS/Linux, Tern automatically provides the user's captured login-shell
	-- PATH to tern.process.run when env.PATH is not overridden. Overriding PATH
	-- with the daemon's launchd INHERITED_PATH would strip Homebrew/asdf/custom tools.
	local envVars: { [string]: string } = {}
	if IS_WINDOWS then
		local goDir = string.match(goBin, "^(.+)[/\\][^/\\]+$") or ""
		local pathParts: { string } = {}
		if goDir ~= "" then
			table.insert(pathParts, goDir)
		end
		if INHERITED_PATH ~= "" then
			table.insert(pathParts, INHERITED_PATH)
		end
		envVars.PATH = table.concat(pathParts, PATH_SEP)
	end

	local pluginVersion = readPluginVersion()
	local argv: { string } = {
		goBin,
		"build",
		"-trimpath",
		"-ldflags",
		"-X main.version=" .. pluginVersion,
		"-o",
		tmpBuildExe,
		"./cmd/tagy",
	}
	local started, spawnErr = pcall(function(): boolean
		tern.process.run(
			argv,
			{
				cwd = tern.plugin.dir,
				env = envVars,
				timeout_ms = 300000,
			},
			function(res: ProcessResult)
				if unloaded then
					building = false
					return
				end
				if res.timed_out then
					finishBuildCycle()
					setBuildState("error", cachedTagyPath, agyPath, "go build timed out after 5 minutes")
					return
				end
				if res.status ~= 0 then
					finishBuildCycle()
					local stderr = sanitizeUtf8(res.stderr)
					local stdout = sanitizeUtf8(res.stdout)
					local combined = if stderr ~= "" then stderr else stdout
					tern.log.error("tagy build failed:\n" .. combined)
					setBuildState("error", cachedTagyPath, agyPath, summarizeBuildFailure(combined))
					return
				end
				if not fileExistsSafe(tmpBuildExe) then
					finishBuildCycle()
					setBuildState("error", cachedTagyPath, agyPath, "go build exited 0 but binary is missing at " .. tmpBuildExe)
					return
				end

				local installArgv: { string }
				local installEnv: { [string]: string } = {}
				if IS_WINDOWS then
					local installCmdFile = BIN_DIR .. "/install-tagy-" .. buildTag .. ".cmd"
					local winScript = string.gsub(installCmdFile, "/", "\\")
					local winBinDir = string.gsub(BIN_DIR, "/", "\\")
					local winShimDir = string.gsub(SHIM_DIR, "/", "\\")
					local winTagy = string.gsub(TAGY_EXE, "/", "\\")
					local winShim = string.gsub(SHIM_AGY_EXE, "/", "\\")
					local winTmp = string.gsub(tmpBuildExe, "/", "\\")
					local batchBody = table.concat({
						"@echo off",
						"chcp 65001 >nul",
						-- Sweep unlocked stale backups from previously closed panes; locked `.old.*`
						-- files held by active panes are silently ignored per-file.
						'for %%F in ("%TAGY_BIN_DIR%\\*.old.*") do del /f /q "%%~fF" >nul 2>nul',
						'for %%F in ("%TAGY_SHIM_DIR%\\*.old.*") do del /f /q "%%~fF" >nul 2>nul',
						'for %%F in ("%TAGY_SHIM_DIR%\\*~") do del /f /q "%%~fF" >nul 2>nul',
						'for %%F in ("%TAGY_BIN_DIR%\\install-tagy-*.cmd") do if /i not "%%~fF"=="%~f0" del /f /q "%%~fF" >nul 2>nul',
						-- Move running executables aside to collision-free `.old.<ts>-<rand>` paths.
						'if exist "%TAGY_DST%" move /y "%TAGY_DST%" "%TAGY_OLD_DST%" >nul 2>nul',
						'if exist "%TAGY_DST%" del /f /q "%TAGY_DST%" >nul 2>nul',
						'if exist "%TAGY_SHIM%" move /y "%TAGY_SHIM%" "%TAGY_OLD_SHIM%" >nul 2>nul',
						'if exist "%TAGY_SHIM%" del /f /q "%TAGY_SHIM%" >nul 2>nul',
						-- Install new binary into both `bin/tagy.exe` and `shims/agy.exe` (with brief
						-- retry if Windows Defender transiently scans the freshly linked PE binary).
						'copy /y "%TAGY_TMP%" "%TAGY_DST%" >nul 2>nul',
						"if errorlevel 1 (",
						"  ping -n 2 127.0.0.1 >nul 2>nul",
						'  copy /y "%TAGY_TMP%" "%TAGY_DST%" >nul || exit /b 1',
						")",
						'move /y "%TAGY_TMP%" "%TAGY_SHIM%" >nul 2>nul',
						"if errorlevel 1 (",
						"  ping -n 2 127.0.0.1 >nul 2>nul",
						'  copy /y "%TAGY_TMP%" "%TAGY_SHIM%" >nul || exit /b 1',
						'  del /f /q "%TAGY_TMP%" >nul 2>nul',
						")",
						-- Best-effort cleanup of `.old.<ts>-<rand>` (succeeds immediately when no pane
						-- holds the old image; silently ignored when an existing pane is still running).
						'del /f /q "%TAGY_OLD_DST%" >nul 2>nul',
						'del /f /q "%TAGY_OLD_SHIM%" >nul 2>nul',
						'for %%F in ("%TAGY_BIN_DIR%\\tagy.next.*.exe") do del /f /q "%%~fF" >nul 2>nul',
						"exit /b 0",
						"",
					}, "\r\n")
					local okWriteScript, writeScriptErr = pcall(tern.fs.write, installCmdFile, batchBody)
					if not okWriteScript then
						finishBuildCycle()
						local fallbackBin = if fileExistsSafe(TAGY_EXE) then TAGY_EXE else nil
						setBuildState("error", fallbackBin, agyPath, "Failed to write installer script: " .. tostring(writeScriptErr))
						return
					end
					installEnv = {
						TAGY_BIN_DIR = winBinDir,
						TAGY_SHIM_DIR = winShimDir,
						TAGY_TMP = winTmp,
						TAGY_DST = winTagy,
						TAGY_SHIM = winShim,
						TAGY_OLD_DST = winTagy .. ".old." .. buildTag,
						TAGY_OLD_SHIM = winShim .. ".old." .. buildTag,
					}
					installArgv = { "cmd.exe", "/d", "/c", winScript }
				else
					-- Atomic POSIX/macOS install: mv(1) replaces bin/tagy on a fresh vnode so
					-- running Apple Silicon binaries are never overwritten in place (which would
					-- invalidate AMFI code-signature pages and trigger SIGKILL), and shims/agy
					-- is atomically swapped via a symlink to ../bin/tagy.
					installArgv = {
						"/bin/sh",
						"-c",
						'mv -f "$1" "$2" && ln -sf ../bin/tagy "$3.next.$$" && mv -f "$3.next.$$" "$3"',
						"sh",
						tmpBuildExe,
						TAGY_EXE,
						SHIM_AGY_EXE,
					}
				end

				local okInstall = pcall(function(): boolean
					tern.process.run(
						installArgv,
						{
							cwd = tern.plugin.dir,
							env = installEnv,
							timeout_ms = 15000,
						},
						function(instRes: ProcessResult)
							if unloaded then
								building = false
								return
							end
							local installFailed = instRes.status ~= 0 or not fileExistsSafe(TAGY_EXE)
							if IS_WINDOWS then
								installFailed = installFailed or not fileExistsSafe(SHIM_AGY_EXE)
							else
								installFailed = installFailed or fileExistsSafe(tmpBuildExe)
							end
							if installFailed then
								finishBuildCycle()
								local stderr = sanitizeUtf8(instRes.stderr)
								local stdout = sanitizeUtf8(instRes.stdout)
								local detail = if stderr ~= "" then stderr else stdout
								tern.log.error("tagy install failed (exit " .. tostring(instRes.status) .. "):\n" .. detail)
								local fallbackBin = if fileExistsSafe(TAGY_EXE) then TAGY_EXE else nil
								setBuildState("error", fallbackBin, agyPath, "Failed to install rebuilt binary: " .. summarizeBuildFailure(detail))
								return
							end
							cachedShimReady = fileExistsSafe(SHIM_AGY_EXE)
							pcall(tern.fs.write, STAMP_FILE, currentStamp)
							local freshAgy = resolveCachedAgyPath()
							probeAgyVersionAsync(freshAgy)
							setBuildState("ready", TAGY_EXE, freshAgy, "tagy ready")
							finishBuildCycle()
						end
					)
					return true
				end)
				if not okInstall then
					finishBuildCycle()
					local fallbackBin = if fileExistsSafe(TAGY_EXE) then TAGY_EXE else nil
					setBuildState("error", fallbackBin, agyPath, "Failed to launch binary installer")
				end
			end
		)
		return true
	end)

	if not started then
		finishBuildCycle()
		setBuildState("error", cachedTagyPath, agyPath, "Failed to start `go build`: " .. tostring(spawnErr))
	end
end

ensureBinaryAsync = function(forceRebuild: boolean)
	if IS_IOS or unloaded then
		return
	end
	if building or stamping then
		if forceRebuild then
			pendingForceRebuild = true
		end
		return
	end

	local agyPath = resolveCachedAgyPath()
	if cachedAgyVersion == nil then
		probeAgyVersionAsync(agyPath)
	end

	stamping = true
	computeSourceStampAsync(function(okStamp: boolean, currentStamp: string)
		stamping = false
		if unloaded or building then
			return
		end
		local shouldForce = forceRebuild or pendingForceRebuild
		pendingForceRebuild = false

		if not okStamp then
			if currentStamp ~= "unloaded" then
				setBuildState("error", cachedTagyPath, agyPath, "Failed to inspect Go sources: " .. currentStamp)
			end
			return
		end

		if not shouldForce and fileExistsSafe(TAGY_EXE) and fileExistsSafe(SHIM_AGY_EXE) and fileExistsSafe(STAMP_FILE) then
			local okRead, savedStamp = pcall(tern.fs.read, STAMP_FILE, 1024)
			if okRead and type(savedStamp) == "string" then
				local cleanSaved = string.gsub(savedStamp, "%s+", "")
				if cleanSaved == currentStamp then
					cachedShimReady = true
					setBuildState("ready", TAGY_EXE, agyPath, "tagy is up to date")
					return
				end
			end
		end

		startGoBuildAsync(currentStamp, agyPath)
	end)
end

-- Host widget: surfaces build progress or errors across attached windows.
tern.chrome.widget("status", {
	name = "Antigravity Build",
	description = "Shows background build status of the tagy frontend binary",
	icon = "sparkle",
	render = function(_pane: StatusPaneInfo?): WidgetView?
		local cleanTitle = sanitizeUtf8(lastStatusDetail)
		local tooltip: string? = if cleanTitle ~= "" then cleanTitle else nil
		if lastStatusState == "building" then
			return {
				text = "Building tagy…",
				icon = "sparkle",
				tone = "accent",
				title = tooltip,
			}
		elseif lastStatusState == "error" then
			return {
				text = "tagy build failed",
				icon = "x-circle",
				tone = "error",
				title = tooltip,
				command = "plugin.agy.rebuild",
			}
		end
		return nil
	end,
})

local function pathContainsEntry(pathStr: string, entry: string): boolean
	local target = string.lower(entry)
	local pattern = if IS_WINDOWS then "[^;]+" else "[^:]+"
	for part in string.gmatch(pathStr, pattern) do
		local cleaned = if IS_WINDOWS then string.gsub(part, '^"(.*)"$', "%1") else part
		if string.lower(cleaned) == target then
			return true
		end
	end
	return false
end

-- Fast, zero-I/O spawn hook (<0.1ms):
-- 1. Prepends Tern-only `shims` + `bin` directories to pane PATH so typing `agy`
--    inside any Tern shell opens the native UI directly (just like `omp`), without
--    touching external terminals, user shell profiles, or the real `agy` binary.
-- 2. Passes resolved TAGY_DATA_DIR, TAGY_AGY_BIN, TAGY_AGY_VERSION, and TAGY_BIN to panes.
-- 3. On Windows, rewrites Command Palette `<tagy> --agent-block` launches to exec directly.
tern.on("spawn", function(spec: SpawnSpec): SpawnSpec?
	if spec.env["TAGY_DATA_DIR"] == nil or spec.env["TAGY_DATA_DIR"] == "" then
		spec.env["TAGY_DATA_DIR"] = tern.plugin.data
	end
	if cachedTagyPath ~= nil and cachedTagyPath ~= "" and (spec.env["TAGY_BIN"] == nil or spec.env["TAGY_BIN"] == "") then
		spec.env["TAGY_BIN"] = cachedTagyPath
	end
	if cachedAgyPath ~= nil and cachedAgyPath ~= "" and (spec.env["TAGY_AGY_BIN"] == nil or spec.env["TAGY_AGY_BIN"] == "") then
		spec.env["TAGY_AGY_BIN"] = cachedAgyPath
	end
	if cachedAgyVersion ~= nil and cachedAgyVersion ~= "" then
		spec.env["TAGY_AGY_VERSION"] = cachedAgyVersion
	end
	local noShim = INHERITED_NO_SHIM or spec.env["TAGY_NO_SHIM"] == "1"
	if cachedShimReady and not noShim then
		local shimEntry = if IS_WINDOWS then string.gsub(SHIM_DIR, "/", "\\") else SHIM_DIR
		local binEntry = if IS_WINDOWS then string.gsub(BIN_DIR, "/", "\\") else BIN_DIR
		local pathKey = if IS_WINDOWS then "Path" else "PATH"
		local basePath = ""
		local hadExplicitPath = false
		for k, v in spec.env do
			if string.lower(k) == "path" then
				hadExplicitPath = true
				if basePath == "" and v ~= "" then
					basePath = v
				end
				spec.env[k] = nil
			end
		end
		-- On POSIX, only mutate PATH when Tern passed an explicit PATH (otherwise
		-- let the login shell construct PATH instead of clobbering it with launchd's
		-- minimal INHERITED_PATH).
		if hadExplicitPath or IS_WINDOWS then
			if basePath == "" then
				basePath = INHERITED_PATH
			end
			local additions: { string } = {}
			if not pathContainsEntry(basePath, shimEntry) then
				table.insert(additions, shimEntry)
			end
			if not pathContainsEntry(basePath, binEntry) then
				table.insert(additions, binEntry)
			end
			if #additions > 0 then
				local prefix = table.concat(additions, PATH_SEP)
				spec.env[pathKey] = if basePath ~= "" then prefix .. PATH_SEP .. basePath else prefix
			elseif basePath ~= "" then
				spec.env[pathKey] = basePath
			end
		end
	end

	-- On Windows, bypass slow PowerShell/cmd startup for Command Palette launches
	-- when the shell argument directly invokes our managed tagy binary.
	if IS_WINDOWS and cachedTagyPath ~= nil and cachedTagyPath ~= "" and #spec.args >= 2 then
		local lastArg = spec.args[#spec.args]
		local normArg = string.lower(string.gsub(lastArg, "\\", "/"))
		local normTagy = string.lower(string.gsub(cachedTagyPath, "\\", "/"))
		local isExactPaletteLaunch = string.find(normArg, normTagy, 1, true) ~= nil
			and string.find(normArg, "%-%-agent%-block") ~= nil
		if isExactPaletteLaunch then
			local directArgs: { string } = { "--agent-block" }
			if string.find(normArg, "%-%-continue") ~= nil then
				table.insert(directArgs, "--continue")
			end
			if string.find(normArg, "%-%-open%-resume") ~= nil then
				table.insert(directArgs, "--open-resume")
			end
			if string.find(normArg, "%-%-dangerously%-skip%-permissions") ~= nil then
				table.insert(directArgs, "--dangerously-skip-permissions")
			end
			spec.program = cachedTagyPath
			spec.args = directArgs
		end
	end
	return spec
end)

tern.on("unload", function()
	unloaded = true
end)

-- Watch for explicit rebuild requests sent by `window.luau` via `tern.kv`.
-- Source SHA-256 verification runs only on plugin load/reload and explicit
-- rebuild requests so steady-state runtime incurs zero background disk I/O.
local function pollRebuildRequests()
	if unloaded or IS_IOS then
		return
	end
	local ok, req = pcall(tern.kv.get, "rebuild_request")
	if ok and req ~= nil then
		pcall(tern.kv.set, "rebuild_request", nil)
		ensureBinaryAsync(true)
	end
	tern.timer(1000, function()
		pollRebuildRequests()
	end)
end

-- Defer initial source scan past cold-start pane restoration so the Luau worker
-- stays 100% idle for every startup `spawn` hook (<0.05ms response, well under
-- the 50ms budget), while starting `pollRebuildRequests` promptly.
pcall(tern.fs.mkdir, tern.plugin.data)
tern.timer(300, function()
	pollRebuildRequests()
end)
local initialDelayMs = if cachedShimReady and cachedTagyPath ~= nil then 1200 else 250
tern.timer(initialDelayMs, function()
	ensureBinaryAsync(false)
end)
