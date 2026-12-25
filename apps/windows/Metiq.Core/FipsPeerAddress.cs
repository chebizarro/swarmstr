using System.Net;
using System.Security.Cryptography;

namespace Metiq;

internal static class FipsPeerAddress
{
    private const string Alphabet = "qpzry9x8gf2tvdw0s3jn54khce6mua7l";
    private static readonly uint[] Generators = [0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3];

    private static uint Step(uint sum, int word)
    {
        uint high = sum >> 25;
        sum = ((sum & 0x1ffffff) << 5) ^ (uint)word;
        for (int i = 0; i < Generators.Length; i++)
            if (((high >> i) & 1) != 0) sum ^= Generators[i];
        return sum;
    }

    // Canonical NIP-19 npub and FIPS address derivation, not a routing proof.
    internal static bool Matches(string npub, IPAddress host)
    {
        if (npub.Length != 63 || !npub.StartsWith("npub1", StringComparison.Ordinal)) return false;
        uint sum = 1, accumulator = 0;
        foreach (char c in "npub") sum = Step(sum, c >> 5);
        sum = Step(sum, 0);
        foreach (char c in "npub") sum = Step(sum, c & 31);
        Span<byte> key = stackalloc byte[32];
        int count = 0, bits = 0;
        for (int i = 5; i < npub.Length; i++)
        {
            int word = Alphabet.IndexOf(npub[i]);
            if (word < 0) return false;
            sum = Step(sum, word);
            if (i >= 57) continue;
            accumulator = (accumulator << 5) | (uint)word;
            bits += 5;
            if (bits >= 8)
            {
                bits -= 8;
                key[count++] = (byte)(accumulator >> bits);
            }
        }
        if (sum != 1 || count != 32 || (accumulator & 15) != 0) return false;
        byte[] hash = SHA256.HashData(key);
        var address = host.GetAddressBytes();
        return address.Length == 16 && address[0] == 0xfd && address.AsSpan(1).SequenceEqual(hash.AsSpan(0, 15));
    }
}
