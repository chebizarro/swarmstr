using System.Runtime.InteropServices;

namespace Metiq.App;

internal static class ArtifactSaveDialog
{
    // WinAppSDK 1.8's path-picker can create an empty file. The common
    // dialog's OFN_NOTESTFILECREATE leaves creation to the fenced publisher.
    internal static string? SelectPath(nint owner)
    {
        const int capacity = 32768;
        nint path = Marshal.StringToHGlobalUni("Artifact".PadRight(capacity - 1, '\0'));
        nint filter = 0;
        try
        {
            filter = Marshal.StringToHGlobalUni("All files\0*.*\0");
            var options = new OpenFileName
            {
                Size = (uint)Marshal.SizeOf<OpenFileName>(), Owner = owner, Filter = filter,
                File = path, MaxFile = capacity,
                Flags = OverwritePrompt | NoChangeDir | PathMustExist | NoTestFileCreate | Explorer,
            };
            if (GetSaveFileNameW(ref options)) return Marshal.PtrToStringUni(path);
            var status = CommDlgExtendedError();
            if (status != 0) throw new IOException("The native save dialog failed.");
            return null;
        }
        finally
        {
            Marshal.FreeHGlobal(filter);
            Marshal.FreeHGlobal(path);
        }
    }

    private const uint OverwritePrompt = 0x00000002, NoChangeDir = 0x00000008, PathMustExist = 0x00000800,
        NoTestFileCreate = 0x00010000, Explorer = 0x00080000;

    [StructLayout(LayoutKind.Sequential)]
    private struct OpenFileName
    {
        internal uint Size;
        internal nint Owner, Instance, Filter, CustomFilter;
        internal uint MaxCustomFilter, FilterIndex;
        internal nint File;
        internal uint MaxFile;
        internal nint FileTitle;
        internal uint MaxFileTitle;
        internal nint InitialDirectory, Title;
        internal uint Flags;
        internal ushort FileOffset, FileExtension;
        internal nint DefaultExtension, CustomData, Hook, TemplateName, Reserved;
        internal uint ReservedFlags, FlagsEx;
    }

    [DllImport("comdlg32.dll", ExactSpelling = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool GetSaveFileNameW(ref OpenFileName options);

    [DllImport("comdlg32.dll", ExactSpelling = true)]
    private static extern uint CommDlgExtendedError();
}
