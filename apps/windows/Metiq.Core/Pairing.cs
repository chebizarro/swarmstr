using System.Security.Cryptography;

namespace Metiq;

public sealed class Pairing(ProfileStore store, IDeviceVault vault)
{
    // Both remote and local profiles accept an explicitly issued code. There is
    // deliberately no local-file fallback in this operation (including forwards).
    public Task RedeemAsync(NativeProfile profile, string code, CancellationToken cancel) =>
        RedeemAsync(profile, code, cancel, administrator: false);

    public Task RedeemAsync(NativeProfile profile, string code, CancellationToken cancel, bool administrator) =>
        RedeemAsync(profile, code, async (identity, token, ct) =>
        {
            string[] scopes = administrator
                ? ["operator.read", "operator.write", "operator.approvals", "operator.admin"]
                : ["operator.read", "operator.write", "operator.approvals"];
            await using var gateway = await Gateway.DialNetworkAsync(profile, () => (identity, "bootstrapToken", token), ct, scopes: scopes);
            return gateway.IssuedToken;
        }, cancel);

    internal async Task RedeemAsync(NativeProfile profile, string code,
        Func<DeviceIdentity, string, CancellationToken, Task<string?>> redeem, CancellationToken cancel)
    {
        _ = profile.GatewayUri();
        if (string.IsNullOrWhiteSpace(code) || store.Find(profile.Id) is not null ||
            vault.Read(profile, "operator") is not null) throw new GatewayException("pairing-not-new");

        var identity = DeviceIdentity.Create(out var seed);
        try
        {
            var token = await redeem(identity, code, cancel);
            if (string.IsNullOrWhiteSpace(token)) throw new GatewayException("pairing-unconfirmed");
            // Once the server committed, do not abandon persistence on UI cancellation.
            vault.WriteNew(profile, "operator", new Credential(seed, token));
            try { store.Save(profile); }
            catch (Exception e) when (e is IOException or UnauthorizedAccessException)
            { throw new GatewayException("profile-not-saved"); }
        }
        finally { CryptographicOperations.ZeroMemory(seed); }
    }
}
