using System.Diagnostics;
using System.IO;
using System.Net.Http;
using System.Windows;
using Violoop.Core;
using Forms = System.Windows.Forms;

namespace Violoop.Notch;

public partial class App : Application
{
    Mutex? _single;
    Forms.NotifyIcon? _tray;
    NotchWindow? _notch;
    AppSettings _settings = new();
    HistoryStore? _history;

    static string LogPath => Path.Combine(AppSettings.Dir, "notch.log");
    static void Log(string msg)
    {
        try { Directory.CreateDirectory(AppSettings.Dir); File.AppendAllText(LogPath, $"{DateTime.Now:s} {msg}{Environment.NewLine}"); } catch (IOException) { }
    }

    protected override void OnStartup(StartupEventArgs e)
    {
        base.OnStartup(e);
        var args = e.Args;

        // --- phase 2 of a self-update: we ARE the new exe, replace the old one -----
        int ai = Array.IndexOf(args, "--apply-update");
        if (ai >= 0 && ai + 1 < args.Length)
        {
            int pi = Array.IndexOf(args, "--pid");
            int pid = pi >= 0 && pi + 1 < args.Length && int.TryParse(args[pi + 1], out var p) ? p : -1;
            var (start, ok, message) = SelfUpdate.Apply(Environment.ProcessPath!, args[ai + 1], pid, log: Log);
            Log($"apply-update: ok={ok} {message}");
            Process.Start(new ProcessStartInfo(start) { UseShellExecute = false, ArgumentList = { ok ? "--updated" : "--update-failed" } });
            Shutdown();
            return;
        }

        _single = new Mutex(true, @"Local\VioloopNotch", out bool first);
        if (!first) { Shutdown(); return; }

        DispatcherUnhandledException += (_, ex) => { Log("UI error: " + ex.Exception); ex.Handled = true; };
        AppDomain.CurrentDomain.UnhandledException += (_, ex) => Log("fatal: " + ex.ExceptionObject);

        _settings = AppSettings.Load();
        if (TryInstallPerUser()) return;
        if (_settings.StartWithWindows) AppInfo.SetStartWithWindows(true, Environment.ProcessPath!);

        _history = new HistoryStore(Path.Combine(AppSettings.Dir, "history.json"));
        SemVer.TryParse(AppInfo.Version, out var current);
        var updates = new UpdateService(new HttpClient { Timeout = TimeSpan.FromMinutes(10) }, AppInfo.UpdateRepo, "win-v",
            current, AppInfo.PublicKeyPem, Path.Combine(AppSettings.Dir, "updates"))
        { IncludePrereleases = _settings.IncludePrereleases };

        string? notice = null;
        if (args.Contains("--updated")) notice = $"Updated to Violoop {AppInfo.Version}. Your chats are all here.";
        if (args.Contains("--update-failed")) notice = $"The update could not be installed, so Violoop {AppInfo.Version} is still running. Nothing was lost.";
        if (string.IsNullOrEmpty(AppInfo.PublicKeyPem)) Log("no update public key embedded: updates are disabled");

        _notch = new NotchWindow(_settings, _history, updates, notice);
        _notch.Show();
        BuildTray(updates);
    }

    /// <summary>
    /// First run from Downloads (or anywhere): copy the portable exe to
    /// %LOCALAPPDATA%\Programs\Violoop so it can update itself without admin rights.
    /// </summary>
    bool TryInstallPerUser()
    {
        var exe = Environment.ProcessPath!;
        if (string.Equals(Path.GetFullPath(exe), Path.GetFullPath(AppInfo.InstalledExe), StringComparison.OrdinalIgnoreCase)) return false;
        if (Environment.GetCommandLineArgs().Contains("--portable")) return false;
        try
        {
            Directory.CreateDirectory(AppInfo.InstallDir);
            File.Copy(exe, AppInfo.InstalledExe, overwrite: true);
            _single?.ReleaseMutex();
            _single?.Dispose();
            _single = null;
            Process.Start(new ProcessStartInfo(AppInfo.InstalledExe) { UseShellExecute = false });
            Shutdown();
            return true;
        }
        catch (Exception ex) when (ex is IOException or UnauthorizedAccessException)
        {
            Log("per-user install skipped: " + ex.Message);   // keep running from where we are
            return false;
        }
    }

    void BuildTray(UpdateService updates)
    {
        _tray = new Forms.NotifyIcon
        {
            Text = "Violoop",
            Visible = true,
            Icon = new System.Drawing.Icon(GetResourceStream(new Uri("pack://application:,,,/Assets/violoop.ico")).Stream),
        };
        var menu = new Forms.ContextMenuStrip();
        menu.Items.Add("Open  (Ctrl+Alt+Space)", null, (_, _) => _notch?.Expand());
        menu.Items.Add("Check for updates", null, async (_, _) => { await updates.CheckAsync(); if (updates.State == UpdateState.Available) await updates.DownloadAsync(); _notch?.Expand(); });
        var start = new Forms.ToolStripMenuItem("Start with Windows") { Checked = _settings.StartWithWindows, CheckOnClick = true };
        start.CheckedChanged += (_, _) => { _settings.StartWithWindows = start.Checked; _settings.Save(); AppInfo.SetStartWithWindows(start.Checked, Environment.ProcessPath!); };
        menu.Items.Add(start);
        menu.Items.Add("Settings file…", null, (_, _) => { _settings.Save(); Process.Start(new ProcessStartInfo(Path.Combine(AppSettings.Dir, "settings.json")) { UseShellExecute = true }); });
        menu.Items.Add($"Version {AppInfo.Version}").Enabled = false;
        menu.Items.Add(new Forms.ToolStripSeparator());
        menu.Items.Add("Quit", null, (_, _) => Quit());
        _tray.ContextMenuStrip = menu;
        _tray.MouseClick += (_, e) => { if (e.Button == Forms.MouseButtons.Left) _notch?.Expand(); };
    }

    public void Quit()
    {
        _history?.Save();
        _settings.Save();
        if (_tray is not null) { _tray.Visible = false; _tray.Dispose(); }
        _notch?.Close();
        Shutdown();
    }

    protected override void OnExit(ExitEventArgs e)
    {
        _history?.Save();
        _single?.Dispose();
        base.OnExit(e);
    }
}
