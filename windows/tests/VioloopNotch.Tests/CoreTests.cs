using System.Diagnostics;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using Violoop.Core;
using Xunit;

public class SemVerTests
{
    [Theory]
    [InlineData("1.2.0", "1.1.9", true)]
    [InlineData("1.2.0", "1.2.0-rc1", true)]
    [InlineData("1.2.0-rc2", "1.2.0-rc1", true)]
    [InlineData("1.2.0-rc1", "1.2.0", false)]
    [InlineData("v2.0.0", "1.99.99", true)]
    public void Compares(string a, string b, bool newer)
    {
        Assert.True(SemVer.TryParse(a, out var va));
        Assert.True(SemVer.TryParse(b, out var vb));
        Assert.Equal(newer, va > vb);
    }

    [Fact] public void RejectsGarbage() => Assert.False(SemVer.TryParse("latest", out _));
}

public class VerifierTests
{
    static (ECDsa key, string pubPem) Key()
    {
        var k = ECDsa.Create(ECCurve.NamedCurves.nistP256);
        return (k, k.ExportSubjectPublicKeyInfoPem());
    }

    static string Release(ECDsa key, string content = "exe-bytes")
    {
        var dir = Directory.CreateTempSubdirectory().FullName;
        File.WriteAllText(Path.Combine(dir, "app.exe"), content);
        var sums = $"{ReleaseVerifier.Sha256File(Path.Combine(dir, "app.exe"))}  app.exe\n";
        File.WriteAllText(Path.Combine(dir, "SHA256SUMS"), sums);
        File.WriteAllBytes(Path.Combine(dir, "SHA256SUMS.sig"),
            key.SignData(Encoding.UTF8.GetBytes(sums), HashAlgorithmName.SHA256, DSASignatureFormat.Rfc3279DerSequence));
        return dir;
    }

    [Fact]
    public void AcceptsSignedRelease()
    {
        var (k, pub) = Key();
        ReleaseVerifier.Verify(Release(k), "app.exe", pub);
    }

    [Fact]
    public void RejectsTamperedFile()
    {
        var (k, pub) = Key();
        var dir = Release(k);
        File.AppendAllText(Path.Combine(dir, "app.exe"), "!");
        Assert.Throws<InvalidDataException>(() => ReleaseVerifier.Verify(dir, "app.exe", pub));
    }

    [Fact]
    public void RejectsOtherKey()
    {
        var (k, _) = Key();
        var (_, otherPub) = Key();
        Assert.Throws<InvalidDataException>(() => ReleaseVerifier.Verify(Release(k), "app.exe", otherPub));
    }

    [Fact]
    public void VerifiesOpenSslSignature()
    {
        // Same format the GitHub workflow produces with `openssl dgst -sha256 -sign`.
        if (!File.Exists("/usr/bin/openssl")) return;
        var dir = Directory.CreateTempSubdirectory().FullName;
        string Run(string args) { var p = Process.Start(new ProcessStartInfo("openssl", args) { WorkingDirectory = dir, RedirectStandardError = true })!; p.WaitForExit(); return p.StandardError.ReadToEnd(); }
        Run("ecparam -name prime256v1 -genkey -noout -out k.pem");
        Run("ec -in k.pem -pubout -out pub.pem");
        File.WriteAllText(Path.Combine(dir, "a.exe"), "hello");
        File.WriteAllText(Path.Combine(dir, "SHA256SUMS"), ReleaseVerifier.Sha256File(Path.Combine(dir, "a.exe")) + "  a.exe\n");
        Run("dgst -sha256 -sign k.pem -out SHA256SUMS.sig SHA256SUMS");
        ReleaseVerifier.Verify(dir, "a.exe", File.ReadAllText(Path.Combine(dir, "pub.pem")));
    }
}

public class ReleasePickTests
{
    const string Json = """
    [
      {"tag_name":"device-v9.0.0","draft":false,"prerelease":false,"body":"","assets":[]},
      {"tag_name":"win-v1.3.0","draft":true,"prerelease":false,"body":"","assets":[]},
      {"tag_name":"win-v1.2.0","draft":false,"prerelease":false,"body":"Faster notch","html_url":"u","assets":[
        {"name":"VioloopNotch-1.2.0-win-x64.exe","browser_download_url":"https://x/exe"},
        {"name":"SHA256SUMS","browser_download_url":"https://x/s"}]},
      {"tag_name":"win-v1.2.1-beta","draft":false,"prerelease":true,"body":"","assets":[]},
      {"tag_name":"win-v1.1.0","draft":false,"prerelease":false,"body":"","assets":[]}
    ]
    """;

    [Fact]
    public void PicksNewestStableWindowsRelease()
    {
        SemVer.TryParse("1.1.0", out var cur);
        var r = UpdateService.PickNewest(JsonDocument.Parse(Json).RootElement, "win-v", cur, includePre: false);
        Assert.NotNull(r);
        Assert.Equal("1.2.0", r!.Version.ToString());
        Assert.Equal("Faster notch", r.Notes);
        Assert.True(r.Assets.ContainsKey(r.ExeName));
    }

    [Fact]
    public void NothingWhenUpToDate()
    {
        SemVer.TryParse("1.2.0", out var cur);
        Assert.Null(UpdateService.PickNewest(JsonDocument.Parse(Json).RootElement, "win-v", cur, false));
        Assert.NotNull(UpdateService.PickNewest(JsonDocument.Parse(Json).RootElement, "win-v", cur, true));
    }

    [Fact]
    public async Task OfflineCheckIsSafe()
    {
        SemVer.TryParse("1.0.0", out var cur);
        var http = new HttpClient(new FailingHandler());
        var svc = new UpdateService(http, "o/r", "win-v", cur, "", Path.GetTempPath());
        Assert.Null(await svc.CheckAsync());
        Assert.Equal(UpdateState.Offline, svc.State);
    }

    class FailingHandler : HttpMessageHandler
    {
        protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage r, CancellationToken ct) =>
            throw new HttpRequestException("no network");
    }
}

public class SseTests
{
    [Fact]
    public void ParsesSplitChunks()
    {
        var p = new SseParser();
        Assert.Empty(p.Feed("data: {\"type\":\"tok"));
        var evs = p.Feed("en\",\"text\":\"Hi\"}\n\ndata: {\"type\":\"done\"}\n\n").ToList();
        Assert.Equal(2, evs.Count);
        Assert.Equal("Hi", evs[0]["text"]!.GetValue<string>());
        Assert.Equal("done", evs[1]["type"]!.GetValue<string>());
    }
}

public class HistoryTests
{
    [Fact]
    public void SurvivesReopenAndCorruption()
    {
        var path = Path.Combine(Directory.CreateTempSubdirectory().FullName, "history.json");
        var s = new HistoryStore(path);
        s.Current().Messages.Add(new ChatMessage { Role = "user", Text = "first" });
        s.Save();
        s.Current().Messages.Add(new ChatMessage { Role = "assistant", Text = "second" });
        s.Save();                                   // history.json.bak now holds "first"
        Assert.Equal(2, new HistoryStore(path).Current().Messages.Count);

        File.WriteAllText(path, "{ truncated");    // simulate a corrupted file
        var recovered = new HistoryStore(path);
        Assert.Equal("first", recovered.Current().Messages[0].Text);
        Assert.NotEmpty(Directory.GetFiles(Path.GetDirectoryName(path)!, "history.json.corrupt-*"));
    }
}

public class SelfUpdateTests
{
    [Fact]
    public void ReplacesTargetAndKeepsBackup()
    {
        var dir = Directory.CreateTempSubdirectory().FullName;
        var target = Path.Combine(dir, "VioloopNotch.exe");
        var src = Path.Combine(dir, "new.exe");
        File.WriteAllText(target, "old");
        File.WriteAllText(src, "new");
        var (start, ok, _) = SelfUpdate.Apply(src, target, oldPid: int.MaxValue - 7);
        Assert.True(ok);
        Assert.Equal(target, start);
        Assert.Equal("new", File.ReadAllText(target));
        Assert.Equal("old", File.ReadAllText(SelfUpdate.BackupPath(target)));
    }

    [Fact]
    public void RestoresOldVersionWhenCopyFails()
    {
        var dir = Directory.CreateTempSubdirectory().FullName;
        var target = Path.Combine(dir, "VioloopNotch.exe");
        File.WriteAllText(target, "old");
        var (_, ok, _) = SelfUpdate.Apply(Path.Combine(dir, "missing.exe"), target, int.MaxValue - 7);
        Assert.False(ok);
        Assert.Equal("old", File.ReadAllText(target));
    }
}
