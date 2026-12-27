#if METIQ_TEST_NOSTRC
using System.Runtime.InteropServices;
using System.Text.Json;
using System.Threading.Channels;
using Metiq.App.Nostr;
using Metiq.Conformance;
using Microsoft.AspNetCore.Http;
using Xunit;

namespace Metiq.Tests;

public sealed class RelayChatTests
{
    // Public scalar 1 and 2 test identities, never application keys.
    private const string Client = "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798";
    private const string Daemon = "c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee5";
    private static readonly string ClientSecret = new string('0', 63) + "1";
    private static readonly string DaemonSecret = new string('0', 63) + "2";

    [Fact]
    public async Task ReauthenticatesAfterSocketLossAndResumesWithoutPublicationReplay()
    {
        Facade.RequireAbi();
        using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(30));
        var ct = deadline.Token;
        var updates = Channel.CreateUnbounded<ChatUpdate>();
        var serverDone = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
        var port = new TaskCompletionSource<Uri>(TaskCreationOptions.RunContinuationsAsynchronously);
        int connections = 0;
        await using var relay = await LoopbackServer.StartAsync(async context => {
            if (!context.WebSockets.IsWebSocketRequest)
            {
                Assert.Equal("application/nostr+json", context.Request.Headers.Accept.ToString());
                await context.Response.WriteAsJsonAsync(new { supported_nips = new[] { 42, 59 }, limitation = new { auth_required = true } }, ct);
                return;
            }
            using var ws = await context.WebSockets.AcceptWebSocketAsync();
            var endpoint = (await port.Task.WaitAsync(ct)).AbsoluteUri;
            var n = Interlocked.Increment(ref connections);
            string challenge = "windows-arm64-" + n;
            Task Send(params object[] fields) => LoopbackServer.Send(ws, fields, ct);
            async Task<JsonElement> Read() => (await LoopbackServer.Read(ws, ct)).Frame;
            try
            {
                await Send("AUTH", challenge);
                var auth = await Read();
                Assert.Equal("AUTH", auth[0].GetString());
                Assert.True(NostrEvent.Verified(auth[1].GetRawText()));
                Assert.Equal(Client, auth[1].GetProperty("pubkey").GetString());
                Assert.Equal(22242, auth[1].GetProperty("kind").GetInt32());
                var tags = auth[1].GetProperty("tags");
                Assert.Equal(endpoint, tags[0][1].GetString());
                Assert.Equal(challenge, tags[1][1].GetString());
                await Send("OK", new string('0', 64), false, "uncorrelated fixture reply");
                await Send("OK", EventId(auth[1]), true, "challenge accepted");
                var request = await Read();
                Assert.Equal("REQ", request[0].GetString());
                string sub = request[1].GetString()!;
                if (n == 1)
                {
                    Assert.Equal(10002, request[2].GetProperty("kinds")[0].GetInt32());
                    Assert.Equal(Daemon, request[2].GetProperty("authors")[0].GetString());
                    var list = Sign(Daemon, DaemonSecret, 10002, RelayChatWire.Now, [["r", endpoint, "read"]], "");
                    await Send("EVENT", sub, list);
                    await Send("EOSE", sub);
                    var close = await Read();
                    Assert.Equal("CLOSE", close[0].GetString());
                    Assert.Equal(sub, close[1].GetString());
                    return;
                }
                Assert.InRange(n, 2, 3);
                Assert.Equal(1059, request[2].GetProperty("kinds")[0].GetInt32());
                Assert.Equal(Client, request[2].GetProperty("#p")[0].GetString());
                Assert.Equal(256, request[2].GetProperty("limit").GetInt32());
                await Send("EOSE", sub);
                var publication = await Read();
                Assert.Equal("EVENT", publication[0].GetString());
                var opened = RelayChatWire.Open(publication[1], Daemon, Client, 1450, RelayChatWire.Now,
                    (peer, cipher) => Decrypt(DaemonSecret, peer, cipher));
                using var payload = JsonDocument.Parse(opened.Content);
                var msg = payload.RootElement.GetProperty("message_id").GetString()!;
                Assert.Equal(n == 2 ? "before loss" : "after recovery", payload.RootElement.GetProperty("text").GetString());
                if (n == 2)
                {
                    await Send("OK", EventId(publication[1]), false, "auth-required: fixture rejection");
                    ws.Abort();
                    return;
                }
                await Send("OK", EventId(publication[1]), true, "stored");
                var final = Wrap(Daemon, DaemonSecret, Client, 1451,
                    JsonSerializer.Serialize(new { v = 1, message_id = msg, session = "fixture", run_id = "run", seq = 3, state = "final", text = "reply" }));
                await Send("EVENT", sub, final);
                await Send("EVENT", sub, final);
                await Send("OK", new string('0', 64), true, "after duplicate");
                var shutdown = await Read();
                Assert.Equal("CLOSE", shutdown[0].GetString());
                Assert.Equal(sub, shutdown[1].GetString());
                serverDone.TrySetResult();
            }
            catch (Exception error) { serverDone.TrySetException(error); updates.Writer.TryComplete(error); }
        }, ct);
        port.SetResult(relay.Address);
        var chat = new RelayChat(Client, Daemon, "fixture", [relay.Address],
            (kind, time, tags, text) => Sign(Client, ClientSecret, kind, time, tags, text),
            (msg, text) => Wrap(Client, ClientSecret, Daemon, 1450, JsonSerializer.Serialize(new { v = 1, message_id = msg, session = "fixture", text })),
            (peer, cipher) => Decrypt(ClientSecret, peer, cipher), () => { }, update => updates.Writer.TryWrite(update), loopback: true);
        await using (chat)
        {
            async Task<ChatUpdate> Next() => await updates.Reader.ReadAsync(ct);
            Assert.Equal("ready", (await Next()).Kind);
            Assert.Equal("live", (await Next()).Kind);
            var first = await chat.SendAsync("before loss");
            var denial = await Next();
            Assert.Equal(new ChatUpdate("publication", first, false, "auth-required: fixture rejection"), denial);
            Assert.Equal("disconnected", (await Next()).Kind);
            Assert.Equal("ready", (await Next()).Kind);
            Assert.Equal("live", (await Next()).Kind);
            var second = await chat.SendAsync("after recovery");
            Assert.Equal(new ChatUpdate("publication", second, true, "stored"), await Next());
            var reply = await Next();
            Assert.Equal(new ChatRun(second, "fixture", "run", 3, "final", "reply"), reply.Run);
        }
        await serverDone.Task.WaitAsync(ct);
        Assert.Equal(3, connections);
        while (updates.Reader.TryRead(out var update)) Assert.NotEqual("run", update.Kind);
    }

    [Fact]
    public async Task DiscoveryRequiresEoseAndAnAuthDenialCannotAuthorizeTheChatSocket()
    {
        using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(20));
        var ct = deadline.Token;
        var port = new TaskCompletionSource<Uri>(TaskCreationOptions.RunContinuationsAsynchronously);
        var denied = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
        var updates = Channel.CreateUnbounded<ChatUpdate>();
        int connections = 0;
        await using var relay = await LoopbackServer.StartAsync(async context => {
            if (!context.WebSockets.IsWebSocketRequest)
            {
                await context.Response.WriteAsJsonAsync(new { supported_nips = new[] { 42, 59 }, limitation = new { auth_required = true } }, ct);
                return;
            }
            using var ws = await context.WebSockets.AcceptWebSocketAsync();
            var endpoint = (await port.Task.WaitAsync(ct)).AbsoluteUri;
            var generation = Interlocked.Increment(ref connections);
            async Task<JsonElement> Read() => (await LoopbackServer.Read(ws, ct)).Frame;
            Task Send(params object[] fields) => LoopbackServer.Send(ws, fields, ct);
            try
            {
                await Send("AUTH", $"challenge-{generation}");
                var auth = await Read();
                Assert.Equal("AUTH", auth[0].GetString());
                Assert.True(NostrEvent.Verified(auth[1].GetRawText()));
                if (generation == 1)
                {
                    await Send("OK", EventId(auth[1]), true, "discovery only");
                    var req = await Read();
                    var id = req[1].GetString()!;
                    await Send("EVENT", id, Sign(Daemon, DaemonSecret, 10002, RelayChatWire.Now, [["r", endpoint]], ""));
                    await Send("EOSE", id);
                    var close = await Read();
                    Assert.Equal("CLOSE", close[0].GetString());
                    return;
                }
                Assert.Equal(2, generation);
                await Send("OK", EventId(auth[1]), false, "restricted: denied on new socket");
                var last = await ws.ReceiveAsync(new byte[256].AsMemory(), ct);
                Assert.Equal(System.Net.WebSockets.WebSocketMessageType.Close, last.MessageType); // Not REQ or EVENT.
                denied.TrySetResult();
            }
            catch (Exception err) { denied.TrySetException(err); updates.Writer.TryComplete(err); }
        }, ct);
        port.SetResult(relay.Address);
        await using var chat = new RelayChat(Client, Daemon, "fixture", [relay.Address],
            (kind, time, tags, text) => Sign(Client, ClientSecret, kind, time, tags, text),
            (_, _) => throw new InvalidOperationException("Must not wrap after AUTH rejection."),
            (_, _) => throw new InvalidOperationException("Must not decrypt after AUTH rejection."),
            () => { }, update => updates.Writer.TryWrite(update), loopback: true);
        Assert.Equal(new ChatUpdate("closed", Reason: "restricted: denied on new socket"), await updates.Reader.ReadAsync(ct));
        Assert.Equal("stopped", (await updates.Reader.ReadAsync(ct)).Kind);
        await Assert.ThrowsAsync<InvalidOperationException>(() => chat.SendAsync("no publication"));
        await denied.Task.WaitAsync(ct);
        Assert.Equal(2, connections);
    }

    private static string EventId(JsonElement ev) => ev.GetProperty("id").GetString()!;

    private static string Decrypt(string key, string peer, string cipher)
    {
        var rc = Facade.Decrypt(key, peer, cipher, out var output, out var length);
        try { Facade.Check(rc); return Marshal.PtrToStringUTF8(output, (int)length)!; }
        finally { Facade.FreeSecret(output, length); }
    }

    private static JsonElement Sign(string pubkey, string key, int kind, long created_at, string[][] tags, string content)
    {
        var native = NewEvent();
        try
        {
            Facade.Check(ReadUnsigned(native, JsonSerializer.Serialize(new { pubkey, kind, created_at, tags, content }), IntPtr.Zero));
            Facade.Check(SignNative(native, key));
            using var parsed = JsonDocument.Parse(Facade.Take(0, Serialize(native)));
            return parsed.RootElement.Clone();
        }
        finally { FreeEvent(native); }
    }

    private static JsonElement Wrap(string pubkey, string key, string recipient, int kind, string content)
    {
        var created_at = RelayChatWire.Now;
        string[][] tags = [["p", recipient]];
        var id = NostrEvent.Id(JsonSerializer.Serialize(new { pubkey, kind, created_at, tags, content }));
        var data = JsonSerializer.SerializeToUtf8Bytes(new { id, pubkey, kind, created_at, tags, content });
        var cipher = Facade.Take(Encrypt(key, recipient, data, (uint)data.Length, out var output), output);
        var seal = Sign(pubkey, key, 13, created_at, [], cipher);
        using var wrap = JsonDocument.Parse(Facade.Take(Facade.WrapSeal(seal.GetRawText(), recipient, out output), output));
        return wrap.RootElement.Clone();
    }

    private const string Core = "libnostr.dll", Shim = "libnostr-facade.dll";
    [DllImport(Core, EntryPoint = "nostr_event_new", CallingConvention = CallingConvention.Cdecl)]
    private static extern IntPtr NewEvent();
    [DllImport(Core, EntryPoint = "nostr_event_free", CallingConvention = CallingConvention.Cdecl)]
    private static extern void FreeEvent(IntPtr ev);
    [DllImport(Core, EntryPoint = "nostr_event_deserialize_unsigned", CallingConvention = CallingConvention.Cdecl)]
    private static extern int ReadUnsigned(IntPtr ev, [MarshalAs(UnmanagedType.LPUTF8Str)] string json, IntPtr error);
    [DllImport(Core, EntryPoint = "nostr_event_sign", CallingConvention = CallingConvention.Cdecl)]
    private static extern int SignNative(IntPtr ev, string key);
    [DllImport(Core, EntryPoint = "nostr_event_serialize_compact", CallingConvention = CallingConvention.Cdecl)]
    private static extern IntPtr Serialize(IntPtr ev);
    [DllImport(Shim, EntryPoint = "nf_nip44_encrypt", CallingConvention = CallingConvention.Cdecl)]
    private static extern int Encrypt(string key, string peer, byte[] data, uint length, out IntPtr output);
}
#endif
