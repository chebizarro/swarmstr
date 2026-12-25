# Metiq Wake Spotter

Standalone PocketSphinx 5.0.4 keyword-spotting package. Build with CMake and
install into a private staging directory; the resulting native library,
US English acoustic model, phrase dictionary and two license notices travel
together. No general language model or full dictionary is shipped. The
only input is in-memory 16 kHz mono PCM; the only output is match/no match
(or error). The decoder must be destroyed on microphone stop/lock, not
carried across capture sessions.

Example: open with paths to `acoustic/` and `pronunciation.dict`, feed one or
more native-endian int16 sample buffers, then close on a match or error.
No part of this package authorizes microphone or network access.
