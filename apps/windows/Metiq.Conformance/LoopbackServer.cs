using System.Net;
using System.Net.WebSockets;
using System.Security.Cryptography.X509Certificates;
using System.Text.Json;
using Microsoft.AspNetCore.Builder;
using Microsoft.AspNetCore.Hosting;
using Microsoft.AspNetCore.Http;
using Microsoft.Extensions.Logging;

namespace Metiq.Conformance;

internal sealed class LoopbackServer(WebApplication app, Uri address) : IAsyncDisposable
{
    internal Uri Address { get; } = address;
    internal static async Task<LoopbackServer> StartAsync(RequestDelegate run, CancellationToken cancel, X509Certificate2? certificate = null)
    {
        var builder = WebApplication.CreateSlimBuilder();
        builder.Logging.ClearProviders();
        builder.WebHost.ConfigureKestrel(options => options.Listen(IPAddress.Loopback, 0, port =>
        {
            if (certificate is not null) port.UseHttps(certificate);
        }));
        var app = builder.Build();
        app.UseWebSockets();
        app.Run(run);
        await app.StartAsync(cancel);
        return new LoopbackServer(app, new UriBuilder(app.Urls.Single()) { Scheme = certificate is null ? "ws" : "wss" }.Uri);
    }

    public async ValueTask DisposeAsync()
    {
        using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(3));
        await app.StopAsync(deadline.Token);
        await app.DisposeAsync();
    }

    internal static Task Send(WebSocket socket, object frame, CancellationToken ct) =>
        socket.SendAsync(new ArraySegment<byte>(JsonSerializer.SerializeToUtf8Bytes(frame)), WebSocketMessageType.Text, true, ct);

    internal static async Task<(JsonElement Frame, byte[]? Binary)> Read(WebSocket socket, CancellationToken ct)
    {
        using var output = new MemoryStream();
        var buffer = new byte[4096];
        ValueWebSocketReceiveResult result;
        do
        {
            result = await socket.ReceiveAsync(buffer.AsMemory(), ct);
            if (result.MessageType == WebSocketMessageType.Close)
            {
                if (socket.State == WebSocketState.CloseReceived)
                    await socket.CloseOutputAsync(WebSocketCloseStatus.NormalClosure, "", ct);
                return (default, null);
            }
            output.Write(buffer, 0, result.Count);
            Check.That(output.Length < 1024 * 1024, "fixture request exceeds limit");
        } while (!result.EndOfMessage);
        var bytes = output.ToArray();
        var split = result.MessageType == WebSocketMessageType.Binary ? Array.IndexOf(bytes, (byte)10) : -1;
        using var document = JsonDocument.Parse(split < 0 ? bytes : bytes.AsMemory(0, split));
        return (document.RootElement.Clone(), split < 0 ? null : bytes[(split + 1)..]);
    }
}

internal static class Check
{
    internal static void That(bool condition, string description)
    {
        if (!condition) throw new InvalidDataException(description);
    }
    internal static void Equal(JsonElement expected, JsonElement actual, string description)
    {
        if (expected.ValueKind != JsonValueKind.Undefined)
            That(actual.ValueKind != JsonValueKind.Undefined && JsonElement.DeepEquals(expected, actual), description);
    }
}
