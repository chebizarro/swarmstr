# Hook into the pinned nostrc build without patching its source or link dependencies.
if(NOT CMAKE_CURRENT_SOURCE_DIR STREQUAL CMAKE_SOURCE_DIR)
  return()
endif()

function(metiq_add_nostrc_probes)
  find_package(PkgConfig REQUIRED)
  pkg_check_modules(METIQ_JANSSON REQUIRED IMPORTED_TARGET jansson)
  add_executable(metiq-nostrc-vectors "${CMAKE_CURRENT_FUNCTION_LIST_DIR}/nostrc-vectors.c")
  target_link_libraries(metiq-nostrc-vectors PRIVATE nip17 nip59 nostr_nip44_core nostr PkgConfig::METIQ_JANSSON)
  add_executable(metiq-nostrc-loopback "${CMAKE_CURRENT_FUNCTION_LIST_DIR}/nostrc-loopback.c")
  target_link_libraries(metiq-nostrc-loopback PRIVATE nostr_nip46_core nip11 nostr nostr_json)
endfunction()
cmake_language(DEFER CALL metiq_add_nostrc_probes)
