using System.Net.Http.Headers;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using System.Text.RegularExpressions;

namespace Violoop.Core;

/// <summary>Semantic version (MAJOR.MINOR.PATCH[-pre]); a release sorts after its pre-releases.</summary>
public readonly record struct SemVer(int Major, int Minor, int Patch, string Pre) : IComparable<SemVer>
{
    static readonly Regex Rx = new(@"^v?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?(?:\+.*)?$", RegexOptions.Compiled);

    public static bool TryParse(string? s, out SemVer v)
    {
        v = default;
        var m = Rx.Match(s?.Trim() ?? "");
        if (!m.Success) return false;
        v = new SemVer(int.Parse(m.Groups[1].Value), int.Parse(m.Groups[2].Value), int.Parse(m.Groups[3].Value), m.Groups[4].Value);
        return true;
    }

    public int CompareTo(SemVer o)
    {
        int c = Major.CompareTo(o.Major);
        if (c == 0) c = Minor.CompareTo(o.Minor);
        if (c == 0) c = Patch.CompareTo(o.Patch);
        if (c != 0) return c;
        if (Pre == o.Pre) return 0;
        if (Pre == "") return 1;
        if (o.Pre == "") return -1;
        return string.CompareOrdinal(Pre, o.Pre);
    }

    public static bool operator >(SemVer a, SemVer b) => a.CompareTo(b) > 0;
    public static bool operator <(SemVer a, SemVer b) => a.CompareTo(b) < 0;
    public override string ToString() => Pre == "" ? $"{Major}.{Minor}.{Patch}" : $"{Major}.{Minor}.{Patch}-{Pre}";
}

/// <summary>Checks SHA256SUMS + SHA256SUMS.sig (ECDSA P-256, DER) exactly like the device does.</summary>
public static class ReleaseVerifier
{
    public static Dictionary<string, string> ParseSums(string text)
    {
        var d = new Dictionary<string, string>(StringComparer.Ordinal);
        foreach (var raw in text.Split('\n'))
        {
            var parts = raw.Trim().Split((char[]?)null, StringSplitOptions.RemoveEmptyEntries);
            if (parts.Length == 2 && Regex.IsMatch(parts[0], "^[0-9a-f]{64}$"))
                d[parts[1].TrimStart('*')] = parts[0];
        }
        return d;
    }

    public static bool VerifySignature(string publicKeyPem, byte[] data, byte[] derSignature)
    {
        using var ec = ECDsa.Create();
        ec.ImportFromPem(publicKeyPem);
        return ec.VerifyData(data, derSignature, HashAlgorithmName.SHA256, DSASignatureFormat.Rfc3279DerSequence);
    }

    public static string Sha256File(string path)
    {
        using var f = File.OpenRead(path);
        return Convert.ToHexString(SHA256.HashData(f)).ToLowerInvariant();
    }

    /// <summary>Throws <see cref="InvalidDataException"/> unless the file is signed and intact.</summary>
    public static void Verify(string dir, string fileName, string publicKeyPem)
    {
        var sums = File.ReadAllBytes(Path.Combine(dir, "SHA256SUMS"));
        var sig = File.ReadAllBytes(Path.Combine(dir, "SHA256SUMS.sig"));
        if (!VerifySignature(publicKeyPem, sums, sig))
            throw new InvalidDataException("Update signature is not valid.");
        if (!ParseSums(Encoding.UTF8.GetString(sums)).TryGetValue(fileName, out var expected))
            throw new InvalidDataException($"{fileName} is not listed in SHA256SUMS.");
        if (Sha256File(Path.Combine(dir, fileName)) != expected)
            throw new InvalidDataException("Update checksum does not match.");
    }
}

public sealed record ReleaseInfo(SemVer Version, string Tag, string Notes, string Url, IReadOnlyDictionary<string, string> Assets)
{
    public string ExeName => $"VioloopNotch-{Version}-win-x64.exe";
}

public enum UpdateState { Idle, Checking, UpToDate, Offline, Available, Downloading, Ready, Error }

/// <summary>GitHub Releases based updater. Never throws to callers: failures land in <see cref="State"/>.</summary>
public sealed class UpdateService
{
    readonly HttpClient _http;
    readonly string _repo, _tagPrefix, _publicKeyPem, _workDir;
    public SemVer Current { get; }
    public UpdateState State { get; private set; } = UpdateState.Idle;
    public ReleaseInfo? Latest { get; private set; }
    public string? Error { get; private set; }
    public string? StagedExe { get; private set; }
    public int Progress { get; private set; }
    public bool IncludePrereleases { get; set; }
    public event Action? Changed;

    public UpdateService(HttpClient http, string repo, string tagPrefix, SemVer current, string publicKeyPem, string workDir)
    {
        _http = http; _repo = repo; _tagPrefix = tagPrefix; Current = current; _publicKeyPem = publicKeyPem; _workDir = workDir;
    }

    void Set(UpdateState s, string? err = null) { State = s; Error = err; Changed?.Invoke(); }

    public static ReleaseInfo? PickNewest(JsonElement releases, string tagPrefix, SemVer current, bool includePre)
    {
        ReleaseInfo? best = null;
        foreach (var r in releases.EnumerateArray())
        {
            if (r.GetProperty("draft").GetBoolean()) continue;
            if (r.GetProperty("prerelease").GetBoolean() && !includePre) continue;
            var tag = r.GetProperty("tag_name").GetString() ?? "";
            if (!tag.StartsWith(tagPrefix, StringComparison.Ordinal)) continue;
            if (!SemVer.TryParse(tag[tagPrefix.Length..], out var v)) continue;
            if (best is not null && !(v > best.Version)) continue;
            var assets = new Dictionary<string, string>();
            foreach (var a in r.GetProperty("assets").EnumerateArray())
                assets[a.GetProperty("name").GetString()!] = a.GetProperty("browser_download_url").GetString()!;
            best = new ReleaseInfo(v, tag, r.TryGetProperty("body", out var b) ? b.GetString() ?? "" : "",
                r.TryGetProperty("html_url", out var u) ? u.GetString() ?? "" : "", assets);
        }
        return best is not null && best.Version > current ? best : null;
    }

    public async Task<ReleaseInfo?> CheckAsync(CancellationToken ct = default)
    {
        Set(UpdateState.Checking);
        try
        {
            using var req = new HttpRequestMessage(HttpMethod.Get, $"https://api.github.com/repos/{_repo}/releases?per_page=30");
            req.Headers.UserAgent.Add(new ProductInfoHeaderValue("VioloopNotch", Current.ToString()));
            req.Headers.Accept.Add(new MediaTypeWithQualityHeaderValue("application/vnd.github+json"));
            using var resp = await _http.SendAsync(req, ct);
            resp.EnsureSuccessStatusCode();
            using var doc = JsonDocument.Parse(await resp.Content.ReadAsStringAsync(ct));
            Latest = PickNewest(doc.RootElement, _tagPrefix, Current, IncludePrereleases);
            Set(Latest is null ? UpdateState.UpToDate : UpdateState.Available);
            return Latest;
        }
        catch (Exception e) when (e is HttpRequestException or TaskCanceledException or IOException)
        {
            Set(UpdateState.Offline, "Can't reach GitHub right now. Will try again later.");
        }
        catch (Exception e)
        {
            Set(UpdateState.Error, e.Message);
        }
        return null;
    }

    /// <summary>Downloads and verifies the release; returns the verified exe path or null.</summary>
    public async Task<string?> DownloadAsync(CancellationToken ct = default)
    {
        var rel = Latest;
        if (rel is null) return null;
        try
        {
            foreach (var need in new[] { rel.ExeName, "SHA256SUMS", "SHA256SUMS.sig" })
                if (!rel.Assets.ContainsKey(need)) throw new InvalidDataException($"Release is missing {need}.");
            var dir = Path.Combine(_workDir, rel.Version.ToString());
            Directory.CreateDirectory(dir);
            Set(UpdateState.Downloading);
            foreach (var name in new[] { "SHA256SUMS", "SHA256SUMS.sig", rel.ExeName })
                await DownloadFileAsync(rel.Assets[name], Path.Combine(dir, name), name == rel.ExeName, ct);
            ReleaseVerifier.Verify(dir, rel.ExeName, _publicKeyPem);
            StagedExe = Path.Combine(dir, rel.ExeName);
            Set(UpdateState.Ready);
            return StagedExe;
        }
        catch (Exception e) when (e is HttpRequestException or TaskCanceledException or IOException)
        {
            Set(UpdateState.Offline, "Download interrupted. It will resume next time.");
        }
        catch (Exception e)
        {
            Set(UpdateState.Error, e.Message);
        }
        return null;
    }

    async Task DownloadFileAsync(string url, string dest, bool reportProgress, CancellationToken ct)
    {
        var part = dest + ".part";
        using var req = new HttpRequestMessage(HttpMethod.Get, url);
        req.Headers.UserAgent.Add(new ProductInfoHeaderValue("VioloopNotch", Current.ToString()));
        long existing = File.Exists(part) ? new FileInfo(part).Length : 0;
        if (existing > 0) req.Headers.Range = new RangeHeaderValue(existing, null);
        using var resp = await _http.SendAsync(req, HttpCompletionOption.ResponseHeadersRead, ct);
        if (existing > 0 && resp.StatusCode != System.Net.HttpStatusCode.PartialContent) existing = 0; // server ignored Range
        resp.EnsureSuccessStatusCode();
        long total = (resp.Content.Headers.ContentLength ?? 0) + existing;
        await using (var src = await resp.Content.ReadAsStreamAsync(ct))
        await using (var dst = new FileStream(part, existing > 0 ? FileMode.Append : FileMode.Create, FileAccess.Write))
        {
            var buf = new byte[1 << 16];
            long done = existing;
            int n;
            while ((n = await src.ReadAsync(buf, ct)) > 0)
            {
                await dst.WriteAsync(buf.AsMemory(0, n), ct);
                done += n;
                if (reportProgress && total > 0) { Progress = (int)(done * 100 / total); Changed?.Invoke(); }
            }
        }
        File.Move(part, dest, overwrite: true);
    }
}
