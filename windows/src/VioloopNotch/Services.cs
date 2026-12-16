using System.IO;
using System.Reflection;
using System.Runtime.InteropServices;
using System.Text.Json;
using Microsoft.Win32;
using NAudio.Wave;

namespace Violoop.Notch;

public sealed class AppSettings
{
    public string DeviceUrl { get; set; } = "http://10.55.0.1:8765";
    public string? DeviceToken { get; set; }
    public bool StartWithWindows { get; set; } = true;
    public bool IncludePrereleases { get; set; }
    public bool IncludeScreen { get; set; } = true;
    public double UpdateCheckHours { get; set; } = 6;

    public static string Dir => Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData), "Violoop");
    static string FilePath => Path.Combine(Dir, "settings.json");
    static readonly JsonSerializerOptions Opts = new() { WriteIndented = true };

    public static AppSettings Load()
    {
        try { if (File.Exists(FilePath)) return JsonSerializer.Deserialize<AppSettings>(File.ReadAllText(FilePath)) ?? new(); }
        catch (JsonException) { }
        return new AppSettings();
    }

    public void Save()
    {
        Directory.CreateDirectory(Dir);
        var tmp = FilePath + ".tmp";
        File.WriteAllText(tmp, JsonSerializer.Serialize(this, Opts));
        File.Move(tmp, FilePath, true);
    }
}

public static class AppInfo
{
    public static string Version =>
        Assembly.GetExecutingAssembly().GetCustomAttribute<AssemblyInformationalVersionAttribute>()?.InformationalVersion.Split('+')[0] ?? "0.0.0";

    public static string UpdateRepo =>
        Assembly.GetExecutingAssembly().GetCustomAttributes<AssemblyMetadataAttribute>().FirstOrDefault(a => a.Key == "UpdateRepo")?.Value ?? "kstrlai/agent";

    public static string PublicKeyPem
    {
        get
        {
            using var s = Assembly.GetExecutingAssembly().GetManifestResourceStream("update-pubkey.pem");
            return s is null ? "" : new StreamReader(s).ReadToEnd();
        }
    }

    /// <summary>Per-user install location: writable without admin, so self-update always works.</summary>
    public static string InstallDir => Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData), "Programs", "Violoop");
    public static string InstalledExe => Path.Combine(InstallDir, "VioloopNotch.exe");

    public static void SetStartWithWindows(bool on, string exe)
    {
        using var k = Registry.CurrentUser.OpenSubKey(@"Software\Microsoft\Windows\CurrentVersion\Run", writable: true);
        if (k is null) return;
        if (on) k.SetValue("Violoop", $"\"{exe}\""); else k.DeleteValue("Violoop", false);
    }
}

static class Native
{
    public const int GWL_EXSTYLE = -20;
    public const int WS_EX_TOOLWINDOW = 0x00000080;
    public const int WS_EX_APPWINDOW = 0x00040000;
    public const int WM_HOTKEY = 0x0312;
    public const uint MOD_ALT = 0x1, MOD_CONTROL = 0x2, MOD_NOREPEAT = 0x4000;
    public const uint VK_SPACE = 0x20;

    [DllImport("user32.dll")] public static extern int GetWindowLong(IntPtr hWnd, int nIndex);
    [DllImport("user32.dll")] public static extern int SetWindowLong(IntPtr hWnd, int nIndex, int dwNewLong);
    [DllImport("user32.dll")] public static extern bool RegisterHotKey(IntPtr hWnd, int id, uint fsModifiers, uint vk);
    [DllImport("user32.dll")] public static extern bool UnregisterHotKey(IntPtr hWnd, int id);
    [DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr hWnd);
}

/// <summary>PC microphone -> 16 kHz mono s16le chunks of 100 ms, with a simple end-of-speech detector.</summary>
public sealed class VoiceCapture : IDisposable
{
    WaveInEvent? _wave;
    public event Action<byte[], double>? Chunk;      // pcm, level 0..1
    public event Action? SilenceAfterSpeech;
    public bool Active => _wave is not null;
    double _quietMs;
    bool _heard;

    public static bool HasMicrophone => WaveInEvent.DeviceCount > 0;

    public void Start()
    {
        if (_wave is not null) return;
        _quietMs = 0; _heard = false;
        _wave = new WaveInEvent { WaveFormat = new WaveFormat(16000, 16, 1), BufferMilliseconds = 100, NumberOfBuffers = 4 };
        _wave.DataAvailable += (_, e) =>
        {
            var pcm = new byte[e.BytesRecorded];
            Buffer.BlockCopy(e.Buffer, 0, pcm, 0, e.BytesRecorded);
            double level = Level(pcm);
            Chunk?.Invoke(pcm, level);
            if (level > 0.06) { _heard = true; _quietMs = 0; }
            else if (_heard && (_quietMs += 100) >= 1300) SilenceAfterSpeech?.Invoke();
        };
        _wave.StartRecording();
    }

    public void Stop()
    {
        var w = _wave;
        _wave = null;
        if (w is null) return;
        try { w.StopRecording(); } catch (NAudio.MmException) { }
        w.Dispose();
    }

    static double Level(byte[] pcm)
    {
        int n = pcm.Length / 2;
        if (n == 0) return 0;
        double sum = 0;
        for (int i = 0; i < n; i += 4) { short s = BitConverter.ToInt16(pcm, i * 2); sum += (double)s * s; }
        return Math.Min(1.0, Math.Sqrt(sum / (n / 4.0)) / 8000.0);
    }

    public void Dispose() => Stop();
}
