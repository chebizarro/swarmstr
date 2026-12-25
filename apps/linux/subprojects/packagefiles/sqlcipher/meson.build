project('sqlcipher', 'c', version: '4.14.0')
crypto = dependency('libcrypto')
cc = meson.get_compiler('c')
amalgamation = custom_target('sqlcipher-amalgamation',
  input: 'configure', output: ['sqlite3.c', 'sqlite3.h'],
  command: [find_program('sh'), files('meson-amalgamate.sh'), '@INPUT@', '@OUTDIR@'])
cipher_lib = static_library('metiq-sqlcipher', amalgamation, pic: true,
  c_args: ['-DSQLITE_HAS_CODEC', '-DSQLITE_TEMP_STORE=3', '-DSQLITE_OMIT_LOAD_EXTENSION',
    '-DSQLITE_EXTRA_INIT=sqlcipher_extra_init', '-DSQLITE_EXTRA_SHUTDOWN=sqlcipher_extra_shutdown',
    '-DHAVE_STDINT_H=1', '-fvisibility=hidden'], dependencies: [crypto, dependency('threads'), cc.find_library('m')])
sqlcipher_dep = declare_dependency(link_with: cipher_lib, sources: amalgamation[1],
  include_directories: include_directories('.'),
  dependencies: [crypto, dependency('threads'), cc.find_library('m')])
