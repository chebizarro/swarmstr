using Metiq;
using Metiq.Conformance;

using var deadline = new CancellationTokenSource(TimeSpan.FromMinutes(2));
try
{
    switch (args)
    {
        case ["trace", var path]:
            foreach (var file in Directory.Exists(path) ? Directory.GetFiles(path, "*.jsonl").Order().ToArray() : [path])
            {
                await TraceRunner.RunAsync(file, deadline.Token);
                Console.WriteLine($"PASS {Path.GetFileName(file)}");
            }
            break;
        case ["live", var daemon]:
            await LiveGate.RunAsync(daemon, deadline.Token);
            Console.WriteLine("PASS real daemon v4: pairing, grant, subscribe, streaming, reconnect and history.");
            break;
        case ["outbox-child", var root, var profile, var credential, var recover]:
            if (!OperatingSystem.IsWindows()) return 2;
            OutboxProcess.Run(root, Guid.Parse(profile), Guid.Parse(credential), recover);
            break;
        default:
            Console.Error.WriteLine("Usage: Metiq.Conformance trace <file-or-directory> | live <metiqd.exe>");
            return 2;
    }
    return 0;
}
catch (Exception error)
{
    Console.Error.WriteLine(error is GatewayException g ? $"Gateway gate failed: {g.Code}" : $"Conformance failed: {error.GetType().Name}");
    if (error is GatewayException { Code: "NOT_LINKED", RemoteMessage: var reason } &&
        reason is "forbidden: caller is not an admin" or "forbidden: no control admins configured" or "forbidden: session access denied")
        Console.Error.WriteLine(reason);
    return 1;
}
