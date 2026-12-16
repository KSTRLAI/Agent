using System.Diagnostics;

namespace Violoop.Core;

/// <summary>
/// In-place replacement of the running portable exe.
///
///  1. The old app launches the *verified new exe* with
///     --apply-update "&lt;target&gt;" --pid &lt;old pid&gt; and exits.
///  2. The new exe waits for the old process to exit, moves target -> target.bak,
///     copies itself to target, and starts target with --updated.
///  3. If anything fails, target.bak is moved back and the old version is started
///     with --update-failed. The .bak stays until the next update for manual rollback.
/// </summary>
public static class SelfUpdate
{
    public static string BackupPath(string target) => target + ".bak";

    public static void Launch(string stagedExe, string targetExe)
    {
        Process.Start(new ProcessStartInfo(stagedExe)
        {
            UseShellExecute = false,
            ArgumentList = { "--apply-update", targetExe, "--pid", Environment.ProcessId.ToString() },
        });
    }

    /// <summary>Runs inside the new exe. Returns the path that should be started afterwards.</summary>
    public static (string start, bool ok, string message) Apply(string sourceExe, string targetExe, int oldPid,
        TimeSpan? wait = null, Action<string>? log = null)
    {
        try
        {
            using var p = Process.GetProcessById(oldPid);
            if (!p.WaitForExit((int)(wait ?? TimeSpan.FromSeconds(30)).TotalMilliseconds))
                return (targetExe, false, "old version did not exit");
        }
        catch (ArgumentException) { /* already gone */ }

        var bak = BackupPath(targetExe);
        bool movedOld = false;
        for (int attempt = 0; attempt < 20; attempt++)
        {
            try
            {
                if (File.Exists(targetExe))
                {
                    File.Move(targetExe, bak, overwrite: true);
                    movedOld = true;
                }
                File.Copy(sourceExe, targetExe, overwrite: true);
                log?.Invoke($"installed {sourceExe} -> {targetExe}");
                return (targetExe, true, "updated");
            }
            catch (Exception e) when (e is IOException or UnauthorizedAccessException)
            {
                log?.Invoke($"attempt {attempt}: {e.Message}");
                if (movedOld && !File.Exists(targetExe))
                {
                    try { File.Move(bak, targetExe); movedOld = false; } catch (IOException) { }
                }
                Thread.Sleep(250);
            }
        }
        if (!File.Exists(targetExe) && File.Exists(bak))
        {
            try { File.Move(bak, targetExe); } catch (IOException) { }
        }
        return (targetExe, false, "could not replace the app file (is it read-only or in use?)");
    }
}
