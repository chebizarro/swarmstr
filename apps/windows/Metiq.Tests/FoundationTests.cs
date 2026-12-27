using System.Net;
using System.Net.Sockets;
using System.Net.WebSockets;
using System.Text;
using System.Security.Cryptography;
using System.Security.Cryptography.X509Certificates;
using System.Text.Json;
using System.Text.Json.Nodes;
using Metiq.Conformance;
using Xunit;

namespace Metiq.Tests;

public sealed class FoundationTests
{
    private static string Fixture(string group, string name) => Path.Combine(AppContext.BaseDirectory, group, name);
    private static string TempRoot() => Path.Combine(Path.GetTempPath(), "metiq-windows-test-" + Guid.NewGuid().ToString("N"));

    [Fact]
    public void SharedSigningVectors()
    {
        using var doc = JsonDocument.Parse(File.ReadAllText(Fixture("vectors", "device_auth_v3.json")));
        Assert.NotEmpty(doc.RootElement.EnumerateArray());
        foreach (var vector in doc.RootElement.EnumerateArray())
        {
            var identity = new DeviceIdentity(Convert.FromHexString(vector.String("seedHex")!));
            var connect = vector.GetProperty("connect");
            var signed = DeviceIdentity.Preimage(connect);
            Assert.Equal(vector.String("publicKeyHex"), Convert.ToHexStringLower(identity.PublicKey));
            Assert.Equal(connect.At("device").String("id"), identity.Id);
            Assert.Equal(vector.String("preimageHex"), Convert.ToHexStringLower(signed));
            Assert.Equal(connect.At("device").String("signature"), DeviceIdentity.Base64Url(identity.Sign(signed)));
        }
    }

    [Fact]
    public async Task FipsStopsBeforeTransport()
    {
        using var vectors = JsonDocument.Parse(File.ReadAllText(Fixture("vectors", "fips_derivation.json")));
        foreach (var vector in vectors.RootElement.EnumerateArray())
        {
            var profile = new NativeProfile(1, Guid.NewGuid().ToString(), "fips",
                $"ws://[{vector.String("ipv6")}]:1339/ws", Guid.NewGuid().ToString(), vector.String("npub"));
            var error = await Assert.ThrowsAsync<NotSupportedException>(() => Gateway.DialNetworkAsync(profile,
                () => throw new InvalidOperationException("FIPS must not read credentials"), CancellationToken.None));
            Assert.Equal(NativeProfile.FipsUnavailable, error.Message);

            foreach (var invalid in new[] { profile with { Endpoint = "ws://[fd00::1]:1339/ws" },
                         profile with { Endpoint = "ws://[::1]:1339/ws" },
                         profile with { Peer = profile.Peer![..^1] + "q" } })
                await Assert.ThrowsAsync<InvalidDataException>(() => Gateway.DialNetworkAsync(invalid,
                    () => throw new InvalidOperationException("FIPS must not read credentials"), CancellationToken.None));
        }
    }

    [Theory]
    [InlineData(502, "transport")]
    [InlineData(503, "transport")]
    [InlineData(504, "transport")]
    [InlineData(302, "trust")]
    [InlineData(403, "protocol")]
    [InlineData(404, "protocol")]
    public async Task GatewayDistinguishesTemporaryProxyFailuresFromRejectedEndpoints(int code, string expected)
    {
        using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(10));
        using var listener = new TcpListener(IPAddress.Loopback, 0);
        listener.Start();
        var endpoint = $"ws://127.0.0.1:{((IPEndPoint)listener.LocalEndpoint).Port}/ws";
        async Task Answer()
        {
            using var peer = await listener.AcceptTcpClientAsync(deadline.Token);
            using var stream = peer.GetStream();
            using var reader = new StreamReader(stream, leaveOpen: true);
            string? line;
            do { line = await reader.ReadLineAsync(deadline.Token); } while (!string.IsNullOrEmpty(line));
            var location = code == 302 ? "Location: /untrusted\r\n" : "";
            await stream.WriteAsync(Encoding.ASCII.GetBytes($"HTTP/1.1 {code} Fixture\r\n{location}Connection: close\r\nContent-Length: 0\r\n\r\n"), deadline.Token);
        }
        var response = Answer();
        var error = await Assert.ThrowsAsync<GatewayException>(() => Gateway.DialNetworkAsync(
            NativeProfile.Create(endpoint, false), () => throw new InvalidOperationException("credentials must not be read"), deadline.Token));
        await response;
        Assert.Equal(expected, error.Code);
    }

    [Fact]
    public void SharedProfileVectors()
    {
        var vectors = JsonNode.Parse(File.ReadAllText(Fixture("vectors", "native_profile.json")))!;
        var profiles = vectors["profiles"]!.AsObject();
        foreach (var (_, profile) in profiles) NativeProfile.Parse(profile!.ToJsonString());
        foreach (var outcome in new[] { "accept", "reject" })
        foreach (var url in vectors["endpoints"]![outcome]!.AsArray())
        {
            var candidate = profiles["v2_wss"]!.DeepClone();
            candidate["endpoint"] = url!.DeepClone();
            if (outcome == "accept") Assert.Equal("wss", NativeProfile.Parse(candidate.ToJsonString()).GatewayUri().Scheme);
            else Assert.Throws<InvalidDataException>(() => NativeProfile.Parse(candidate.ToJsonString()));
        }
        foreach (var test in vectors["reject_profiles"]!.AsArray())
        {
            var candidate = profiles[(string)test!["base"]!]!.DeepClone().AsObject();
            foreach (var (key, change) in test["changes"]!.AsObject())
                if (change is null) candidate.Remove(key); else candidate[key] = change.DeepClone();
            Assert.Throws<InvalidDataException>(() => NativeProfile.Parse(candidate.ToJsonString()));
        }
        foreach (var test in vectors["storage_cases"]!.AsArray())
        {
            var root = TempRoot();
            try
            {
                foreach (var entry in test!["files"]!.AsArray())
                {
                    var directory = Path.Combine(root, ((string)entry!["directory"]!).Replace("v1", "Profiles").Replace("v2", "Profiles-v2"));
                    Directory.CreateDirectory(directory);
                    var profile = profiles[(string)entry["profile"]!]!;
                    File.WriteAllText(Path.Combine(directory, (string)profile["id"]! + ".json"), profile.ToJsonString());
                }
                if (test["error"] is null)
                {
                    var expected = test["merged"]!.AsArray().Select(name => (string)profiles[(string)name!]!["id"]!);
                    Assert.Equal(expected.Order(), new ProfileStore(root).All.Select(p => p.Id).Order());
                }
                else Assert.Throws<InvalidDataException>(() => new ProfileStore(root));
            }
            finally { Directory.Delete(root, true); }
        }
    }

    public static IEnumerable<object[]> TraceNames() => Directory.GetFiles(Fixture("traces", ""), "*.jsonl")
        .Order().Select(file => new object[] { Path.GetFileName(file) });

    [Theory]
    [MemberData(nameof(TraceNames))]
    public async Task SharedTrace(string name)
    {
        using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(15));
        await TraceRunner.RunAsync(Fixture("traces", name), deadline.Token);
    }

    [Fact]
    public async Task ProfileWSSRequiresValidTLS()
    {
        using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(15));
        using var key = RSA.Create(2048);
        var request = new CertificateRequest("CN=localhost", key, HashAlgorithmName.SHA256, RSASignaturePadding.Pkcs1);
        var san = new SubjectAlternativeNameBuilder();
        san.AddIpAddress(System.Net.IPAddress.Loopback);
        request.CertificateExtensions.Add(san.Build());
        using var generated = request.CreateSelfSigned(DateTimeOffset.UtcNow.AddDays(-1), DateTimeOffset.UtcNow.AddDays(1));
        // Schannel must be able to load the private key in the Win32 TLS provider.
        // No certificate is added to a trust store.
        using var cert = X509CertificateLoader.LoadPkcs12(generated.Export(X509ContentType.Pfx), null);
        int requests = 0;
        await using var server = await LoopbackServer.StartAsync(ctx =>
        {
            Interlocked.Increment(ref requests);
            ctx.Response.StatusCode = 500;
            return Task.CompletedTask;
        }, deadline.Token, cert);
        var vault = new RecordingVault();
        var e = await Assert.ThrowsAsync<GatewayException>(() =>
            Gateway.DialAsync(NativeProfile.Create(server.Address.ToString(), true), vault, deadline.Token));
        Assert.Equal("trust", e.Code);
        Assert.Equal(0, vault.Reads);
        Assert.Equal(0, requests);
    }

    [Fact]
    public async Task UpgradeNeverFollowsRedirect()
    {
        using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(15));
        int targetRequests = 0;
        await using var target = await LoopbackServer.StartAsync(ctx =>
        {
            Interlocked.Increment(ref targetRequests);
            ctx.Response.StatusCode = 500;
            return Task.CompletedTask;
        }, deadline.Token);
        await using var redirect = await LoopbackServer.StartAsync(ctx =>
        {
            ctx.Response.Redirect(target.Address.ToString());
            return Task.CompletedTask;
        }, deadline.Token);
        var vault = new RecordingVault();
        var e = await Assert.ThrowsAsync<GatewayException>(() =>
            Gateway.DialAsync(NativeProfile.Create(redirect.Address.ToString(), false), vault, deadline.Token));
        Assert.Equal("trust", e.Code);
        Assert.Equal(0, targetRequests);
        Assert.Equal(0, vault.Reads);
    }

    [Fact]
    public async Task RemoteNeverReadsLocalBootstrap()
    {
        var store = new ProfileStore();
        var remote = NativeProfile.Create("wss://gateway.example", true);
        var local = NativeProfile.Create("ws://127.0.0.1:1338/", false);
        var vault = new RecordingVault { OnRead = profile => Assert.Equal(remote, profile) };
        vault.WriteNew(local, "operator", new Credential(new byte[32], "local-canary"));
        vault.OnWrite = profile => Assert.Null(store.Find(profile.Id));
        await new Pairing(store, vault).RedeemAsync(remote, "authorized-fixture-code", (_, secret, _) =>
        {
            Assert.Equal("authorized-fixture-code", secret);
            Assert.Null(store.Find(remote.Id));
            return Task.FromResult<string?>("paired-fixture-token");
        }, CancellationToken.None);
        Assert.Equal(remote, store.Find(remote.Id));
        Assert.Equal("paired-fixture-token", vault.Read(remote, "operator")!.Token);
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public async Task AdministratorPairingIsOptInAndReconnectUsesApprovedScopes(bool administrator)
    {
        using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(15));
        var cancel = deadline.Token;
        string[] approved = administrator
            ? ["operator.read", "operator.write", "operator.approvals", "operator.admin"]
            : ["operator.read", "operator.write", "operator.approvals"];
        var frames = new System.Collections.Concurrent.ConcurrentQueue<JsonElement>();
        await using var server = await LoopbackServer.StartAsync(async context =>
        {
            using var socket = await context.WebSockets.AcceptWebSocketAsync();
            await socket.SendAsync("""{"type":"event","event":"connect.challenge","payload":{"nonce":"fixture","ts":1}}"""u8.ToArray().AsMemory(),
                WebSocketMessageType.Text, true, cancel);
            var bytes = new byte[8192];
            using var message = new MemoryStream();
            ValueWebSocketReceiveResult request;
            do
            {
                request = await socket.ReceiveAsync(bytes.AsMemory(), cancel);
                if (request.MessageType != WebSocketMessageType.Text || message.Length + request.Count > bytes.Length) return;
                message.Write(bytes.AsSpan(0, request.Count));
            } while (!request.EndOfMessage);
            using var doc = JsonDocument.Parse(message.GetBuffer().AsMemory(0, (int)message.Length));
            var connect = doc.RootElement.GetProperty("params");
            frames.Enqueue(connect.Clone());
            bool pairing = connect.GetProperty("auth").TryGetProperty("bootstrapToken", out _);
            var hello = JsonSerializer.SerializeToUtf8Bytes(new
            {
                type = "res", id = "connect", ok = true,
                payload = new
                {
                    type = "hello-ok", protocol = 4, server = new { connId = "fixture" },
                    features = new { methods = Array.Empty<string>(), events = Array.Empty<string>() },
                    auth = new { role = "operator", scopes = approved, deviceToken = pairing ? "fixture-issued" : null }
                }
            });
            await socket.SendAsync(hello.AsMemory(), WebSocketMessageType.Text, true, cancel);
            if ((await socket.ReceiveAsync(bytes.AsMemory(), cancel)).MessageType == WebSocketMessageType.Close)
                await socket.CloseOutputAsync(WebSocketCloseStatus.NormalClosure, null, cancel);
        }, cancel);

        var profile = NativeProfile.Create(server.Address.ToString(), false);
        var vault = new RecordingVault();
        var store = new ProfileStore();
        await new Pairing(store, vault).RedeemAsync(profile, "fixture-code", cancel, administrator);
        Assert.Equal(profile, store.Find(profile.Id));
        await using (var connection = await Gateway.DialAsync(profile, vault, cancel))
            Assert.Equal(approved, connection.Scopes);
        Assert.Collection(frames,
            frame =>
            {
                Assert.Equal("fixture-code", frame.GetProperty("auth").String("bootstrapToken"));
                Assert.Equal(approved, frame.GetProperty("scopes").Strings());
            },
            frame =>
            {
                Assert.Equal("fixture-issued", frame.GetProperty("auth").String("deviceToken"));
                Assert.Empty(frame.GetProperty("scopes").Strings());
            });
    }

    [Fact]
    public async Task VaultFailureDoesNotSaveProfile()
    {
        var store = new ProfileStore();
        var profile = NativeProfile.Create("wss://gateway.example", true);
        var vault = new RecordingVault { OnWrite = _ => throw new IOException("test write failure") };
        await Assert.ThrowsAsync<IOException>(() => new Pairing(store, vault).RedeemAsync(
            profile, "code", (_, _, _) => Task.FromResult<string?>("issued"), CancellationToken.None));
        Assert.Empty(store.All);
    }

    [Fact]
    public void DpapiIsRoleAndEndpointBound()
    {
        if (!OperatingSystem.IsWindows()) return;
        var root = TempRoot();
        try
        {
            var vault = new DpapiVault(root);
            var profile = NativeProfile.Create("wss://gateway.example", true);
            vault.WriteNew(profile, "operator", new Credential(new byte[32], "synthetic-token"));
            Assert.Equal("synthetic-token", vault.Read(profile, "operator")!.Token);
            Assert.Null(vault.Read(profile, "node"));
            Assert.Equal("vault-locked", Assert.Throws<GatewayException>(() =>
                vault.Read(profile with { Endpoint = "wss://different.example" }, "operator")).Code);
            Assert.DoesNotContain("synthetic-token", File.ReadAllText(Directory.GetFiles(Path.Combine(root, "DeviceVault")).Single()));
        }
        finally { Directory.Delete(root, true); }
    }

    private sealed class RecordingVault : IDeviceVault
    {
        private readonly Dictionary<(string, string, string), Credential> slots = new();
        public Action<NativeProfile>? OnWrite, OnRead;
        public int Reads;
        public Credential? Read(NativeProfile profile, string role)
        {
            Reads++;
            OnRead?.Invoke(profile);
            return slots.GetValueOrDefault((profile.Id, profile.CredentialRef, role));
        }
        public void WriteNew(NativeProfile profile, string role, Credential value)
        {
            OnWrite?.Invoke(profile);
            slots.Add((profile.Id, profile.CredentialRef, role), new Credential(value.Seed.ToArray(), value.Token));
        }
    }
}
