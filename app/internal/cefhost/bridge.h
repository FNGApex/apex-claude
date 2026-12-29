#ifndef APEXCODE_CEFHOST_BRIDGE_H
#define APEXCODE_CEFHOST_BRIDGE_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#if defined(_WIN32) && defined(CEFHOST_BUILD_DLL)
#define CEFHOST_API __declspec(dllexport)
#else
#define CEFHOST_API
#endif

#if defined(_WIN32)
#define CEFHOST_CB __stdcall
#else
#define CEFHOST_CB
#endif

typedef struct cefhost_config {
    const char* app_name;
    const char* cef_framework_path; /* optional explicit library path */
    const char* framework_dir_path; /* optional explicit framework dir (macOS) */
    const char* main_bundle_path;   /* optional explicit .app bundle root (macOS) */
    const char* subprocess_path;    /* optional explicit helper binary (Linux/Windows) */
    const char* root_cache_path;    /* required per-channel cache root */
    const char* main_url;           /* initial shell URL (loopback RPC server) */
    const char* main_title;
    int main_x;
    int main_y;
    int main_width;
    int main_height;
    int main_min_width;
    int main_min_height;
    int main_has_pos;
    int shell_rpc_port;             /* C-level block for embedded tabs accessing shell RPC */
    uint32_t background_color;      /* ARGB, e.g. 0xFF0D0E10 */
    int frameless;                  /* 1 for custom-titlebar / hidden-inset frameless windows */
    int argc;                       /* process argc (POSIX) */
    char** argv;                    /* process argv (POSIX) */
} cefhost_config_t;

typedef struct cefhost_display {
    int64_t id;
    int x;
    int y;
    int width;
    int height;
    int is_primary;
    float device_scale_factor; /* physical pixels per DIP; 0 when unknown */
} cefhost_display_t;

typedef struct cefhost_rect {
    int x;
    int y;
    int w;
    int h;
} cefhost_rect_t;

#ifdef CEFHOST_BUILD_DLL
typedef struct cefhost_callbacks {
    void (CEFHOST_CB* on_started)(void);
    void (CEFHOST_CB* on_window_closing)(char* window_id);
    void (CEFHOST_CB* on_window_bounds_changed)(char* window_id, int x, int y, int w, int h, int64_t display_id);
    void (CEFHOST_CB* on_devtools_message)(char* tab_id, void* data, int len);
    void (CEFHOST_CB* on_navigation)(char* tab_id, char* url, char* title);
    void (CEFHOST_CB* on_tab_closed)(char* tab_id);
    int  (CEFHOST_CB* on_before_resource_load)(char* tab_id, char* url, char* method, int is_nav);
    void (CEFHOST_CB* on_log)(char* msg);
    void (CEFHOST_CB* on_load_error)(char* tab_id, int error_code, char* error_text, char* failed_url);
    void (CEFHOST_CB* on_render_process_terminated)(char* tab_id, int status, char* reason);
} cefhost_callbacks_t;

CEFHOST_API void cefhost_set_callbacks(const cefhost_callbacks_t* cb);
#endif

/* Lifecycle (runs on the locked main OS thread). */
CEFHOST_API int cefhost_run(const cefhost_config_t* cfg);
CEFHOST_API void cefhost_quit(void);

/* Top-level shell windows (safe from any goroutine; dispatches to TID_UI). */
CEFHOST_API int cefhost_open_window(const char* id,
                                    const char* title,
                                    const char* url,
                                    int x,
                                    int y,
                                    int width,
                                    int height,
                                    int min_w,
                                    int min_h,
                                    int has_pos);
CEFHOST_API int cefhost_close_window(const char* id);
CEFHOST_API int cefhost_focus_window(const char* id);
CEFHOST_API int cefhost_set_window_title(const char* id, const char* title);
CEFHOST_API int cefhost_minimize_window(const char* id);
CEFHOST_API int cefhost_toggle_maximize_window(const char* id);
CEFHOST_API int cefhost_set_window_bounds(const char* id, int x, int y, int width, int height, int has_pos);
CEFHOST_API int cefhost_set_window_min_size(const char* id, int min_w, int min_h);
CEFHOST_API int cefhost_get_displays(cefhost_display_t* out, int max_count);
CEFHOST_API void cefhost_set_all_zoom(double zoom_level);
CEFHOST_API void cefhost_set_all_zoom_ptr(const double* zoom_level);
CEFHOST_API int cefhost_exec_js(const char* window_id, const char* script);
CEFHOST_API char* cefhost_pick_folder(const char* title); /* caller frees with cefhost_free() or free() */
CEFHOST_API void cefhost_free(void* ptr);

/* In-pane embedded Chromium browser overlays (safe from any goroutine; dispatches to TID_UI). */
CEFHOST_API int cefhost_create_embedded_tab(const char* tab_id,
                                            const char* window_id,
                                            const char* cache_path,
                                            const char* initial_url,
                                            int x,
                                            int y,
                                            int w,
                                            int h,
                                            int visible);
CEFHOST_API int cefhost_sync_embedded_bounds(const char* tab_id,
                                             const char* window_id,
                                             int x,
                                             int y,
                                             int w,
                                             int h,
                                             int visible);
CEFHOST_API int cefhost_close_embedded_tab(const char* tab_id);
CEFHOST_API int cefhost_focus_embedded_tab(const char* tab_id);
CEFHOST_API int cefhost_toggle_devtools(const char* tab_id);
CEFHOST_API int cefhost_send_devtools_message(const char* tab_id, const void* json_bytes, size_t len);
CEFHOST_API char* cefhost_inspect_overlay(const char* tab_id); /* caller frees with cefhost_free() or free() */
CEFHOST_API char* cefhost_test_native_input(const char* window_id,
                                            const char* tab_id,
                                            const char* kind,
                                            int x,
                                            int y,
                                            const char* text); /* caller frees with cefhost_free() or free() */

/* Platform abstraction implemented in platform_darwin.m / platform_linux.c / platform_windows.c. */
void* cefhost_platform_load_lib(const char* explicit_path,
                                char* err_buf,
                                size_t err_len,
                                char* resolved_fw_dir,
                                size_t fw_len,
                                char* resolved_bundle_dir,
                                size_t bundle_len);
void* cefhost_platform_get_sym(void* lib, const char* name);
void cefhost_platform_init_app(const char* app_name);
int cefhost_platform_app_is_active(void);
char* cefhost_platform_pick_folder(const char* title);
char* cefhost_platform_inspect_window(void* native_window_handle, void* embedded_browser_handle);
char* cefhost_platform_dispatch_test_input(void* parent_window_handle,
                                           void* embedded_browser_handle,
                                           const char* kind,
                                           int x,
                                           int y,
                                           const char* text);
#if defined(__APPLE__)
void* cefhost_platform_create_embedded_container(void* parent_window_handle,
                                                 int x,
                                                 int y,
                                                 int w,
                                                 int h,
                                                 int visible);
void cefhost_platform_update_embedded_container(void* container_handle,
                                                void* parent_window_handle,
                                                void* embedded_view_handle,
                                                int x,
                                                int y,
                                                int w,
                                                int h,
                                                int visible,
                                                int preserve_shell_focus);
void cefhost_platform_destroy_embedded_container(void* container_handle,
                                                 void* embedded_view_handle);
void cefhost_platform_focus_shell_view(void* parent_window_handle);
int cefhost_platform_embedded_container_info(void* container_handle,
                                             void* parent_window_handle,
                                             int* out_valid,
                                             int* out_visible,
                                             int* out_drawn,
                                             int* out_x,
                                             int* out_y,
                                             int* out_w,
                                             int* out_h,
                                             int* out_sx,
                                             int* out_sy,
                                             int* out_sw,
                                             int* out_sh,
                                             int* out_has_focus);
#endif
#if defined(_WIN32)
void cefhost_platform_configure_window(void* hwnd);
/* Physical screen pixels. With has_pos == 0 only the size is applied. */
void cefhost_platform_set_window_bounds(void* hwnd, int px, int py, int pw, int ph, int has_pos);
/* Shell page zoom as a linear factor (1.0 == 100%), used by the maximize-button hit test. */
void cefhost_platform_set_zoom_factor(double factor);
#endif
#if defined(_WIN32) || defined(__APPLE__)
/* Minimum window size in DIP. */
void cefhost_platform_set_window_min_size(void* window_handle, int min_w, int min_h);
#endif
#if defined(__linux__)
/* Scale requested via GDK_SCALE / QT_SCALE_FACTOR on X11, or 0 when none applies. */
double cefhost_platform_env_scale_factor(void);
#endif

/* URL guard helper (exposed for unit tests too). */
CEFHOST_API int cefhost_is_blocked_shell_url(const char* url, int shell_rpc_port);

/* Embedded overlay guard helpers (exposed for unit tests too). */
CEFHOST_API int cefhost_should_show_embedded_on_focus(int has_bounds, int w, int h, int bg_mode);

/* Grows r to at least min_w x min_h (capped to work) and shifts each grown axis back inside work.
 * Never shrinks. Returns 1 when r changed (exposed for unit tests too). */
CEFHOST_API int cefhost_grow_rect_to_min(cefhost_rect_t* r, const cefhost_rect_t* work, int min_w, int min_h);
#if defined(_WIN32)
/* Maximize-button rect in physical client pixels (exposed for unit tests too). */
CEFHOST_API void cefhost_max_button_rect(int client_w, int dpi, const double* zoom_factor, cefhost_rect_t* out);
#endif

/* Child process launch circuit breaker helpers (exposed for unit tests). */
CEFHOST_API void cefhost_reset_child_launch_tracker(void);
CEFHOST_API int cefhost_eval_child_launch(int64_t now_ms,
                                          const char* ptype,
                                          const char* subtype,
                                          int program_exists,
                                          char* reason_buf,
                                          size_t reason_cap,
                                          int* out_count);

#ifndef CEFHOST_BUILD_DLL
/* Go callbacks (implemented via //export in cef_runtime.go; non-const matches cgo's _cgo_export.h). */
extern void goCEFOnStarted(void);
extern void goCEFOnWindowClosing(char* window_id);
extern void goCEFOnWindowBoundsChanged(char* window_id, int x, int y, int w, int h, int64_t display_id);
extern void goCEFOnDevToolsMessage(char* tab_id, void* data, int len);
extern void goCEFOnNavigation(char* tab_id, char* url, char* title);
extern void goCEFOnTabClosed(char* tab_id);
extern int goCEFOnBeforeResourceLoad(char* tab_id, char* url, char* method, int is_nav);
extern void goCEFLog(char* msg);
extern void goCEFOnLoadError(char* tab_id, int error_code, char* error_text, char* failed_url);
extern void goCEFOnRenderProcessTerminated(char* tab_id, int status, char* reason);
#endif

#ifdef __cplusplus
}
#endif

#endif /* APEXCODE_CEFHOST_BRIDGE_H */
