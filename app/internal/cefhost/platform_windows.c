//go:build ignore

#if defined(_MSC_VER)
#ifndef _CRT_SECURE_NO_WARNINGS
#define _CRT_SECURE_NO_WARNINGS
#endif
#endif

#define COBJMACROS
#define WIN32_LEAN_AND_MEAN
#include <windows.h>
#include <dwmapi.h>
#include <math.h>
#include <objbase.h>
#include <shobjidl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <wchar.h>

#include "bridge.h"

typedef BOOL(WINAPI* set_dpi_awareness_ctx_fn)(HANDLE);

static HICON g_icon_small = NULL;
static HICON g_icon_big = NULL;
static int g_icons_loaded = 0;

void cefhost_platform_init_app(const char* app_name) {
    (void)app_name;
    /* Enable Per-Monitor V2 DPI awareness dynamically so HiDPI scaling is crisp
     * even when launched without an embedded manifest (e.g. dev mode). */
    HMODULE user32 = GetModuleHandleA("user32.dll");
    if (user32) {
        set_dpi_awareness_ctx_fn fn =
            (set_dpi_awareness_ctx_fn)GetProcAddress(user32, "SetProcessDpiAwarenessContext");
        if (fn) {
            /* DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 == (DPI_AWARENESS_CONTEXT)-4 */
            (void)fn((HANDLE)(intptr_t)-4);
        }
    }
}

static void load_app_icons_once(void) {
    if (g_icons_loaded) return;
    g_icons_loaded = 1;

    int sm_x = GetSystemMetrics(SM_CXSMICON);
    int sm_y = GetSystemMetrics(SM_CYSMICON);
    int lg_x = GetSystemMetrics(SM_CXICON);
    int lg_y = GetSystemMetrics(SM_CYICON);

    HMODULE exe_mod = GetModuleHandleW(NULL);
    /* Try embedded icon resource ID 101 (apexcode.rc / IDR_MAINFRAME), then ID 1. */
    const WORD ids[2] = {101, 1};
    for (int i = 0; i < 2 && (!g_icon_small || !g_icon_big); i++) {
        if (!g_icon_small) {
            g_icon_small = (HICON)LoadImageW(exe_mod, MAKEINTRESOURCEW(ids[i]),
                                             IMAGE_ICON, sm_x, sm_y, LR_DEFAULTCOLOR);
        }
        if (!g_icon_big) {
            g_icon_big = (HICON)LoadImageW(exe_mod, MAKEINTRESOURCEW(ids[i]),
                                           IMAGE_ICON, lg_x, lg_y, LR_DEFAULTCOLOR);
        }
    }

    if (g_icon_small && g_icon_big) {
        return;
    }

    /* Fallback for dev builds without embedded .syso resources: load icon.ico next to exe. */
    wchar_t exe_path[MAX_PATH * 4];
    DWORD len = GetModuleFileNameW(NULL, exe_path, (DWORD)(sizeof(exe_path) / sizeof(exe_path[0])));
    if (len > 0 && len < sizeof(exe_path) / sizeof(exe_path[0])) {
        wchar_t* sep = wcsrchr(exe_path, L'\\');
        wchar_t* fsep = wcsrchr(exe_path, L'/');
        if (fsep && (!sep || fsep > sep)) sep = fsep;
        if (sep) {
            *sep = L'\0';
            wchar_t ico_path[MAX_PATH * 4];
            _snwprintf(ico_path, sizeof(ico_path) / sizeof(ico_path[0]) - 1, L"%ls\\icon.ico", exe_path);
            ico_path[sizeof(ico_path) / sizeof(ico_path[0]) - 1] = L'\0';
            if (!g_icon_small) {
                g_icon_small = (HICON)LoadImageW(NULL, ico_path, IMAGE_ICON, sm_x, sm_y, LR_LOADFROMFILE);
            }
            if (!g_icon_big) {
                g_icon_big = (HICON)LoadImageW(NULL, ico_path, IMAGE_ICON, lg_x, lg_y, LR_LOADFROMFILE);
            }
        }
    }
}

static const wchar_t* kApexOrigWndProcProp = L"ApexCodeOrigWndProc";
static const wchar_t* kApexChildOrigProcProp = L"ApexCodeChildOrigWndProc";
static const wchar_t* kApexParentHwndProp = L"ApexCodeParentHwnd";
static const wchar_t* kApexMinSizeProp = L"ApexCodeMinSizeDip"; /* MAKELONG(min_w, min_h) in DIP */

static double g_zoom_factor = 1.0; /* TID_UI only, like the window procs that read it */

void cefhost_platform_set_zoom_factor(double factor) {
    g_zoom_factor = factor > 0.0 ? factor : 1.0;
}

static UINT get_window_dpi_safe(HWND hwnd) {
    typedef UINT(WINAPI* GetDpiForWindowFn)(HWND);
    static GetDpiForWindowFn fn = NULL;
    static int resolved = 0;
    if (!resolved) {
        resolved = 1;
        HMODULE u32 = GetModuleHandleW(L"user32.dll");
        if (u32) {
            fn = (GetDpiForWindowFn)GetProcAddress(u32, "GetDpiForWindow");
        }
    }
    if (fn && hwnd) {
        UINT d = fn(hwnd);
        if (d >= 48) return d;
    }
    return 96;
}

/* Mirrors the MainShell/SettingsShell topbar, whose right edge reads minimize, maximize, close.
 * DIP at every uiScale: 48 topbar height, 8 right padding, 36 button height (vertically centered).
 * CSS px, so also scaled by the page zoom: 28 button width, 2 gap between buttons. */
CEFHOST_API void cefhost_max_button_rect(int client_w, int dpi, const double* zoom_factor, cefhost_rect_t* out) {
    if (!zoom_factor || !out) return;
    double dip = (double)dpi / 96.0;
    double css = dip * *zoom_factor;
    double right = client_w - 8.0 * dip - (28.0 + 2.0) * css; /* skip padding, close button and gap */
    double left = right - 28.0 * css;
    double top = (48.0 - 36.0) / 2.0 * dip;
    double bottom = top + 36.0 * dip;
    out->x = (int)floor(left + 0.5);
    out->y = (int)floor(top + 0.5);
    out->w = (int)floor(right + 0.5) - out->x;
    out->h = (int)floor(bottom + 0.5) - out->y;
}

static int is_point_in_max_button(HWND top_hwnd, LPARAM screen_lparam) {
    if (!top_hwnd) return 0;
    POINT pt = { (int)(short)LOWORD(screen_lparam), (int)(short)HIWORD(screen_lparam) };
    ScreenToClient(top_hwnd, &pt);
    RECT rc;
    if (!GetClientRect(top_hwnd, &rc)) return 0;
    cefhost_rect_t btn = {0, 0, 0, 0};
    cefhost_max_button_rect(rc.right, (int)get_window_dpi_safe(top_hwnd), &g_zoom_factor, &btn);
    return (pt.x >= btn.x && pt.x < btn.x + btn.w && pt.y >= btn.y && pt.y < btn.y + btn.h) ? 1 : 0;
}

/* Sets the minimum tracking size from the shell's DIP minimum, capped to the monitor's work area. This replaces
 * Chromium's value, which comes from the same DIP minimum but uses the wrong display's scale while a minimized
 * window is being restored, so the window would come back too large. */
static void set_min_track_size(HWND hwnd, MINMAXINFO* mmi) {
    DWORD packed = (DWORD)(ULONG_PTR)GetPropW(hwnd, kApexMinSizeProp);
    if (!packed || !mmi) return;
    int dpi = (int)get_window_dpi_safe(hwnd);
    LONG min_w = MulDiv(LOWORD(packed), dpi, 96);
    LONG min_h = MulDiv(HIWORD(packed), dpi, 96);
    MONITORINFO mi;
    memset(&mi, 0, sizeof(mi));
    mi.cbSize = sizeof(mi);
    if (GetMonitorInfoW(MonitorFromWindow(hwnd, MONITOR_DEFAULTTONEAREST), &mi)) {
        LONG work_w = mi.rcWork.right - mi.rcWork.left;
        LONG work_h = mi.rcWork.bottom - mi.rcWork.top;
        if (min_w > work_w) min_w = work_w;
        if (min_h > work_h) min_h = work_h;
    }
    mmi->ptMinTrackSize.x = min_w;
    mmi->ptMinTrackSize.y = min_h;
}

static LRESULT CALLBACK apexcode_child_rwh_proc(HWND hwnd, UINT msg, WPARAM wParam, LPARAM lParam) {
    WNDPROC orig = (WNDPROC)GetPropW(hwnd, kApexChildOrigProcProp);
    if (!orig) {
        return DefWindowProcW(hwnd, msg, wParam, lParam);
    }
    if (msg == WM_NCDESTROY) {
        RemovePropW(hwnd, kApexChildOrigProcProp);
        RemovePropW(hwnd, kApexParentHwndProp);
        SetWindowLongPtrW(hwnd, GWLP_WNDPROC, (LONG_PTR)orig);
        return CallWindowProcW(orig, hwnd, msg, wParam, lParam);
    }
    if (msg == WM_NCHITTEST) {
        HWND top_hwnd = (HWND)GetPropW(hwnd, kApexParentHwndProp);
        if (!top_hwnd) {
            top_hwnd = GetAncestor(hwnd, GA_ROOT);
        }
        if (is_point_in_max_button(top_hwnd, lParam)) {
            /* Return HTTRANSPARENT so Windows bubbles WM_NCHITTEST to top_hwnd -> HTMAXBUTTON (Win11 Snap Layouts). */
            return HTTRANSPARENT;
        }
    }
    return CallWindowProcW(orig, hwnd, msg, wParam, lParam);
}

static BOOL CALLBACK subclass_rwh_child_enum(HWND child, LPARAM lParam) {
    HWND top_hwnd = (HWND)lParam;
    wchar_t cls[128];
    if (GetClassNameW(child, cls, (int)(sizeof(cls) / sizeof(cls[0]))) > 0) {
        if (wcscmp(cls, L"Chrome_RenderWidgetHostHWND") == 0 ||
            wcscmp(cls, L"Chrome_WidgetWin_0") == 0 ||
            wcscmp(cls, L"Intermediate D3D Window") == 0) {
            if (!GetPropW(child, kApexChildOrigProcProp)) {
                WNDPROC prev = (WNDPROC)SetWindowLongPtrW(child, GWLP_WNDPROC, (LONG_PTR)apexcode_child_rwh_proc);
                if (prev && prev != apexcode_child_rwh_proc) {
                    SetPropW(child, kApexChildOrigProcProp, (HANDLE)prev);
                    SetPropW(child, kApexParentHwndProp, (HANDLE)top_hwnd);
                }
            }
        }
    }
    return TRUE;
}

static void subclass_render_children(HWND top_hwnd) {
    if (!top_hwnd) return;
    EnumChildWindows(top_hwnd, subclass_rwh_child_enum, (LPARAM)top_hwnd);
}

static LRESULT CALLBACK apexcode_win_subclass_proc(HWND hwnd, UINT msg, WPARAM wParam, LPARAM lParam) {
    WNDPROC orig = (WNDPROC)GetPropW(hwnd, kApexOrigWndProcProp);
    if (!orig) {
        return DefWindowProcW(hwnd, msg, wParam, lParam);
    }
    if (msg == WM_NCDESTROY) {
        RemovePropW(hwnd, kApexOrigWndProcProp);
        RemovePropW(hwnd, kApexMinSizeProp);
        SetWindowLongPtrW(hwnd, GWLP_WNDPROC, (LONG_PTR)orig);
        return CallWindowProcW(orig, hwnd, msg, wParam, lParam);
    }
    if (msg == WM_GETMINMAXINFO) {
        LRESULT res = CallWindowProcW(orig, hwnd, msg, wParam, lParam);
        set_min_track_size(hwnd, (MINMAXINFO*)lParam);
        return res;
    }
    if (msg == WM_PARENTNOTIFY && LOWORD(wParam) == WM_CREATE) {
        subclass_render_children(hwnd);
    }
    if (msg == WM_NCHITTEST) {
        subclass_render_children(hwnd);
        LRESULT hit = CallWindowProcW(orig, hwnd, msg, wParam, lParam);
        if (hit == HTCLIENT || hit == HTCAPTION) {
            if (is_point_in_max_button(hwnd, lParam)) {
                /* Returning HTMAXBUTTON enables the native Windows 11 Snap Layouts flyout on hover. */
                return HTMAXBUTTON;
            }
        }
        return hit;
    }
    if (msg == WM_NCLBUTTONDOWN && wParam == HTMAXBUTTON) {
        /* Suppress default non-client capture so click-to-toggle maximize fires cleanly on button up. */
        return 0;
    }
    if (msg == WM_NCLBUTTONUP && wParam == HTMAXBUTTON) {
        PostMessageW(hwnd, WM_SYSCOMMAND, IsZoomed(hwnd) ? SC_RESTORE : SC_MAXIMIZE, 0);
        return 0;
    }
    return CallWindowProcW(orig, hwnd, msg, wParam, lParam);
}

void cefhost_platform_configure_window(void* raw_hwnd) {
    HWND hwnd = (HWND)raw_hwnd;
    if (!hwnd) return;

    load_app_icons_once();
    if (g_icon_small) {
        SendMessageW(hwnd, WM_SETICON, ICON_SMALL, (LPARAM)g_icon_small);
    }
    if (g_icon_big) {
        SendMessageW(hwnd, WM_SETICON, ICON_BIG, (LPARAM)g_icon_big);
    }

    /* Opt into Windows 10/11 dark window chrome/borders so frameless dark windows avoid light flashes. */
    BOOL dark = TRUE;
    if (FAILED(DwmSetWindowAttribute(hwnd, 20 /* DWMWA_USE_IMMERSIVE_DARK_MODE */, &dark, sizeof(dark)))) {
        (void)DwmSetWindowAttribute(hwnd, 19 /* pre-20H1 DWMWA_USE_IMMERSIVE_DARK_MODE */, &dark, sizeof(dark));
    }

    if (!GetPropW(hwnd, kApexOrigWndProcProp)) {
        WNDPROC prev = (WNDPROC)SetWindowLongPtrW(hwnd, GWLP_WNDPROC, (LONG_PTR)apexcode_win_subclass_proc);
        if (prev && prev != apexcode_win_subclass_proc) {
            SetPropW(hwnd, kApexOrigWndProcProp, (HANDLE)prev);
        }
    }
    subclass_render_children(hwnd);
}

void cefhost_platform_set_window_min_size(void* raw_hwnd, int min_w, int min_h) {
    HWND hwnd = (HWND)raw_hwnd;
    if (!hwnd || min_w <= 0 || min_h <= 0) return;
    if (min_w > 0xFFFF) min_w = 0xFFFF;
    if (min_h > 0xFFFF) min_h = 0xFFFF;
    SetPropW(hwnd, kApexMinSizeProp, (HANDLE)(ULONG_PTR)(DWORD)MAKELONG(min_w, min_h));
}

void cefhost_platform_set_window_bounds(void* raw_hwnd, int px, int py, int pw, int ph, int has_pos) {
    HWND hwnd = (HWND)raw_hwnd;
    if (!hwnd || pw <= 0 || ph <= 0) return;
    UINT flags = SWP_NOZORDER | SWP_NOACTIVATE;
    if (!has_pos) {
        flags |= SWP_NOMOVE;
    }
    SetWindowPos(hwnd, NULL, px, py, pw, ph, flags);
    if (!has_pos) return;
    /* Crossing to a monitor with another DPI delivers WM_DPICHANGED inside SetWindowPos, and Chromium answers
     * by applying a rescaled rect. The window is on the target monitor now, so the exact rect sticks. */
    RECT rc;
    if (GetWindowRect(hwnd, &rc) &&
        (rc.left != px || rc.top != py || rc.right - rc.left != pw || rc.bottom - rc.top != ph)) {
        SetWindowPos(hwnd, NULL, px, py, pw, ph, flags);
    }
}

int cefhost_platform_app_is_active(void) {
    const char* bg = getenv("APEXCODE_BACKGROUND");
    if (bg && strcmp(bg, "1") == 0) return 0;
    const char* na = getenv("APEXCODE_NO_ACTIVATE");
    if (na && strcmp(na, "1") == 0) return 0;
    HWND fg = GetForegroundWindow();
    if (!fg) return 0;
    DWORD fg_pid = 0;
    GetWindowThreadProcessId(fg, &fg_pid);
    return (fg_pid == GetCurrentProcessId()) ? 1 : 0;
}

static void copy_str(char* dst, size_t dst_len, const char* src) {
    if (!dst || dst_len == 0) return;
    if (!src) {
        dst[0] = '\0';
        return;
    }
    strncpy(dst, src, dst_len - 1);
    dst[dst_len - 1] = '\0';
}

static void normalize_slashes_w(wchar_t* s) {
    if (!s) return;
    for (; *s; s++) {
        if (*s == L'/') *s = L'\\';
    }
}

static HMODULE load_dll_altered_w(const wchar_t* path) {
    if (!path || !*path) return NULL;
    wchar_t full[MAX_PATH * 4];
    DWORD n = GetFullPathNameW(path, (DWORD)(sizeof(full) / sizeof(full[0])), full, NULL);
    if (n > 0 && n < sizeof(full) / sizeof(full[0])) {
        normalize_slashes_w(full);
        return LoadLibraryExW(full, NULL, LOAD_WITH_ALTERED_SEARCH_PATH);
    }
    return LoadLibraryExW(path, NULL, LOAD_WITH_ALTERED_SEARCH_PATH);
}

void* cefhost_platform_load_lib(const char* explicit_path,
                                char* err_buf,
                                size_t err_len,
                                char* resolved_fw_dir,
                                size_t fw_len,
                                char* resolved_bundle_dir,
                                size_t bundle_len) {
    copy_str(resolved_fw_dir, fw_len, "");
    copy_str(resolved_bundle_dir, bundle_len, "");
    copy_str(err_buf, err_len, "");

    if (explicit_path && *explicit_path) {
        int wlen = MultiByteToWideChar(CP_UTF8, 0, explicit_path, -1, NULL, 0);
        if (wlen > 0) {
            wchar_t* wpath = (wchar_t*)malloc((size_t)wlen * sizeof(wchar_t));
            if (wpath) {
                MultiByteToWideChar(CP_UTF8, 0, explicit_path, -1, wpath, wlen);
                normalize_slashes_w(wpath);
                HMODULE h = load_dll_altered_w(wpath);
                free(wpath);
                if (h) return (void*)h;
            }
        }
    }

    wchar_t exe_path[MAX_PATH * 4];
    DWORD len = GetModuleFileNameW(NULL, exe_path, (DWORD)(sizeof(exe_path) / sizeof(exe_path[0])));
    if (len > 0 && len < sizeof(exe_path) / sizeof(exe_path[0])) {
        wchar_t* sep = wcsrchr(exe_path, L'\\');
        wchar_t* fsep = wcsrchr(exe_path, L'/');
        if (fsep && (!sep || fsep > sep)) sep = fsep;
        if (sep) {
            *sep = L'\0';
            wchar_t dll_path[MAX_PATH * 4];
            _snwprintf(dll_path, sizeof(dll_path) / sizeof(dll_path[0]) - 1, L"%ls\\libcef.dll", exe_path);
            dll_path[sizeof(dll_path) / sizeof(dll_path[0]) - 1] = L'\0';
            HMODULE h = load_dll_altered_w(dll_path);
            if (h) return (void*)h;
        }
    }

    wchar_t env_dir[MAX_PATH * 4];
    DWORD elen = GetEnvironmentVariableW(L"APEXCODE_CEF_DIR", env_dir, (DWORD)(sizeof(env_dir) / sizeof(env_dir[0])));
    if (elen > 0 && elen < sizeof(env_dir) / sizeof(env_dir[0])) {
        normalize_slashes_w(env_dir);
        wchar_t dll_path[MAX_PATH * 4];
        _snwprintf(dll_path, sizeof(dll_path) / sizeof(dll_path[0]) - 1, L"%ls\\Release\\libcef.dll", env_dir);
        dll_path[sizeof(dll_path) / sizeof(dll_path[0]) - 1] = L'\0';
        HMODULE h = load_dll_altered_w(dll_path);
        if (h) return (void*)h;
    }

    HMODULE h = LoadLibraryW(L"libcef.dll");
    if (h) return (void*)h;

    snprintf(err_buf, err_len, "LoadLibrary(libcef.dll) failed (err=%lu)", (unsigned long)GetLastError());
    return NULL;
}

void* cefhost_platform_get_sym(void* lib, const char* name) {
    if (!lib || !name) return NULL;
    return (void*)GetProcAddress((HMODULE)lib, name);
}

char* cefhost_platform_pick_folder(const char* title) {
    HRESULT hr = CoInitializeEx(NULL, COINIT_APARTMENTTHREADED | COINIT_DISABLE_OLE1DDE);
    BOOL did_init = SUCCEEDED(hr);
    char* result = NULL;

    IFileOpenDialog* dialog = NULL;
    hr = CoCreateInstance(&CLSID_FileOpenDialog, NULL, CLSCTX_ALL,
                          &IID_IFileOpenDialog, (void**)&dialog);
    if (SUCCEEDED(hr) && dialog) {
        DWORD opts = 0;
        if (SUCCEEDED(IFileOpenDialog_GetOptions(dialog, &opts))) {
            IFileOpenDialog_SetOptions(dialog, opts | FOS_PICKFOLDERS | FOS_FORCEFILESYSTEM);
        }
        if (title && *title) {
            int wlen = MultiByteToWideChar(CP_UTF8, 0, title, -1, NULL, 0);
            if (wlen > 0) {
                wchar_t* wtitle = (wchar_t*)malloc((size_t)wlen * sizeof(wchar_t));
                if (wtitle) {
                    MultiByteToWideChar(CP_UTF8, 0, title, -1, wtitle, wlen);
                    IFileOpenDialog_SetTitle(dialog, wtitle);
                    free(wtitle);
                }
            }
        }
        if (SUCCEEDED(IFileOpenDialog_Show(dialog, NULL))) {
            IShellItem* item = NULL;
            if (SUCCEEDED(IFileOpenDialog_GetResult(dialog, &item)) && item) {
                PWSTR wpath = NULL;
                if (SUCCEEDED(IShellItem_GetDisplayName(item, SIGDN_FILESYSPATH, &wpath)) && wpath) {
                    int ulen = WideCharToMultiByte(CP_UTF8, 0, wpath, -1, NULL, 0, NULL, NULL);
                    if (ulen > 0) {
                        result = (char*)malloc((size_t)ulen);
                        if (result) {
                            WideCharToMultiByte(CP_UTF8, 0, wpath, -1, result, ulen, NULL, NULL);
                        }
                    }
                    CoTaskMemFree(wpath);
                }
                IShellItem_Release(item);
            }
        }
        IFileOpenDialog_Release(dialog);
    }

    if (did_init) {
        CoUninitialize();
    }
    return result;
}

char* cefhost_platform_inspect_window(void* native_window_handle, void* embedded_browser_handle) {
    (void)native_window_handle;
    (void)embedded_browser_handle;
    return NULL;
}

char* cefhost_platform_dispatch_test_input(void* parent_window_handle,
                                           void* embedded_browser_handle,
                                           const char* kind,
                                           int x,
                                           int y,
                                           const char* text) {
    (void)parent_window_handle;
    (void)embedded_browser_handle;
    (void)kind;
    (void)x;
    (void)y;
    (void)text;
    return NULL;
}
