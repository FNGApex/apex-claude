//go:build darwin && cef

#import <Cocoa/Cocoa.h>
#include <dlfcn.h>
#include <libgen.h>
#include <limits.h>
#include <mach-o/dyld.h>
#include <stdlib.h>
#include <string.h>

#include "include/base/cef_build.h"
#include "include/cef_application_mac.h"
#include "bridge.h"

/* Required by CEF on macOS: NSApplication subclass implementing CefAppProtocol. */
@interface ApexCEFApplication : NSApplication <CefAppProtocol> {
@private
    BOOL handlingSendEvent_;
}
@end

@implementation ApexCEFApplication

- (BOOL)isHandlingSendEvent {
    return handlingSendEvent_;
}

- (void)setHandlingSendEvent:(BOOL)handlingSendEvent {
    handlingSendEvent_ = handlingSendEvent;
}

- (void)sendEvent:(NSEvent*)event {
    BOOL prev = handlingSendEvent_;
    handlingSendEvent_ = YES;
    @try {
        [super sendEvent:event];
    } @finally {
        handlingSendEvent_ = prev;
    }
}

/* ApexCode must NEVER programmatically steal OS focus from users or agents.
 * User-initiated clicks, Dock activation, and Cmd+Tab are handled directly by
 * macOS WindowServer/LaunchServices without invoking these methods.
 * A future explicit "Notify" mode can gate opt-in activation here. */
- (void)activateIgnoringOtherApps:(BOOL)flag {
    (void)flag;
}

#if defined(MAC_OS_VERSION_14_0) && MAC_OS_X_VERSION_MAX_ALLOWED >= MAC_OS_VERSION_14_0
- (void)activate {
    /* Intentional no-op: prevent Chromium/CEF internals from stealing focus. */
}
#endif

@end

@interface ApexCEFAppDelegate : NSObject <NSApplicationDelegate>
@end

@implementation ApexCEFAppDelegate

- (NSApplicationTerminateReply)applicationShouldTerminate:(NSApplication*)sender {
    (void)sender;
    /* Route Cmd+Q through CEF's clean shutdown so Go ServiceShutdown() and cef_shutdown() run. */
    cefhost_quit();
    return NSTerminateCancel;
}

- (BOOL)applicationShouldTerminateAfterLastWindowClosed:(NSApplication*)sender {
    (void)sender;
    return NO;
}

@end

static ApexCEFAppDelegate* g_app_delegate = nil;

static void install_main_menu(const char* app_name) {
    NSString* title = (app_name && *app_name)
        ? [NSString stringWithUTF8String:app_name]
        : @"ApexCode";

    NSMenu* mainMenu = [[NSMenu alloc] initWithTitle:@""];

    /* Application Menu */
    NSMenuItem* appItem = [[NSMenuItem alloc] init];
    [mainMenu addItem:appItem];
    NSMenu* appMenu = [[NSMenu alloc] initWithTitle:title];
    [appMenu addItemWithTitle:[NSString stringWithFormat:@"About %@", title]
                       action:@selector(orderFrontStandardAboutPanel:)
                keyEquivalent:@""];
    [appMenu addItem:[NSMenuItem separatorItem]];
    [appMenu addItemWithTitle:[NSString stringWithFormat:@"Hide %@", title]
                       action:@selector(hide:)
                keyEquivalent:@"h"];
    NSMenuItem* hideOthers = [appMenu addItemWithTitle:@"Hide Others"
                                                action:@selector(hideOtherApplications:)
                                         keyEquivalent:@"h"];
    [hideOthers setKeyEquivalentModifierMask:(NSEventModifierFlagCommand | NSEventModifierFlagOption)];
    [appMenu addItemWithTitle:@"Show All"
                       action:@selector(unhideAllApplications:)
                keyEquivalent:@""];
    [appMenu addItem:[NSMenuItem separatorItem]];
    [appMenu addItemWithTitle:[NSString stringWithFormat:@"Quit %@", title]
                       action:@selector(terminate:)
                keyEquivalent:@"q"];
    [appItem setSubmenu:appMenu];

    /* Edit Menu (required for Cmd+Z/X/C/V/A in both shell and embedded Chromium tabs) */
    NSMenuItem* editItem = [[NSMenuItem alloc] init];
    [mainMenu addItem:editItem];
    NSMenu* editMenu = [[NSMenu alloc] initWithTitle:@"Edit"];
    [editMenu addItemWithTitle:@"Undo" action:@selector(undo:) keyEquivalent:@"z"];
    NSMenuItem* redo = [editMenu addItemWithTitle:@"Redo" action:@selector(redo:) keyEquivalent:@"z"];
    [redo setKeyEquivalentModifierMask:(NSEventModifierFlagCommand | NSEventModifierFlagShift)];
    [editMenu addItem:[NSMenuItem separatorItem]];
    [editMenu addItemWithTitle:@"Cut" action:@selector(cut:) keyEquivalent:@"x"];
    [editMenu addItemWithTitle:@"Copy" action:@selector(copy:) keyEquivalent:@"c"];
    [editMenu addItemWithTitle:@"Paste" action:@selector(paste:) keyEquivalent:@"v"];
    [editMenu addItemWithTitle:@"Select All" action:@selector(selectAll:) keyEquivalent:@"a"];
    [editItem setSubmenu:editMenu];

    /* Window Menu (no Cmd+W keyEquivalent here: Cmd+W closes the active tab in the shell
     * rather than terminating the entire host window). */
    NSMenuItem* winItem = [[NSMenuItem alloc] init];
    [mainMenu addItem:winItem];
    NSMenu* winMenu = [[NSMenu alloc] initWithTitle:@"Window"];
    [winMenu addItemWithTitle:@"Minimize" action:@selector(performMiniaturize:) keyEquivalent:@"m"];
    [winMenu addItemWithTitle:@"Close Window" action:@selector(performClose:) keyEquivalent:@""];
    [winItem setSubmenu:winMenu];

    [NSApp setMainMenu:mainMenu];
    [NSApp setWindowsMenu:winMenu];
}

static int is_silent_mode(void) {
    const char* bg = getenv("APEXCODE_BACKGROUND");
    if (bg && strcmp(bg, "1") == 0) return 1;
    const char* na = getenv("APEXCODE_NO_ACTIVATE");
    if (na && strcmp(na, "1") == 0) return 1;
    return 0;
}

void cefhost_platform_init_app(const char* app_name) {
    @autoreleasepool {
        int silent = is_silent_mode();
        ApexCEFApplication* app = (ApexCEFApplication*)[ApexCEFApplication sharedApplication];
        [app setActivationPolicy:(silent ? NSApplicationActivationPolicyProhibited
                                         : NSApplicationActivationPolicyRegular)];
        if (!g_app_delegate) {
            g_app_delegate = [[ApexCEFAppDelegate alloc] init];
        }
        [app setDelegate:g_app_delegate];
        install_main_menu(app_name);
        /* Never call [app activateIgnoringOtherApps:YES]: ApexCode must not steal focus. */
    }
}

int cefhost_platform_app_is_active(void) {
    if (is_silent_mode()) {
        return 0;
    }
    return [NSApp isActive] ? 1 : 0;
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

    /* 1. Explicit override if provided. */
    if (explicit_path && *explicit_path) {
        void* h = dlopen(explicit_path, RTLD_LAZY | RTLD_LOCAL | RTLD_FIRST);
        if (h) {
            char tmp[PATH_MAX];
            copy_str(tmp, sizeof(tmp), explicit_path);
            copy_str(resolved_fw_dir, fw_len, dirname(tmp));
            return h;
        }
    }

    /* 2. App bundle layout: <App>.app/Contents/MacOS/<exe> -> Contents/Frameworks/CEF.framework */
    char raw_exe[PATH_MAX];
    uint32_t sz = (uint32_t)sizeof(raw_exe);
    if (_NSGetExecutablePath(raw_exe, &sz) == 0) {
        char real_exe[PATH_MAX];
        const char* base = realpath(raw_exe, real_exe) ? real_exe : raw_exe;
        char copy[PATH_MAX];
        copy_str(copy, sizeof(copy), base);
        char macos_buf[PATH_MAX];
        copy_str(macos_buf, sizeof(macos_buf), dirname(copy));         /* .../Contents/MacOS */
        char contents_buf[PATH_MAX];
        copy_str(contents_buf, sizeof(contents_buf), dirname(macos_buf)); /* .../Contents */
        char contents_copy[PATH_MAX];
        copy_str(contents_copy, sizeof(contents_copy), contents_buf);
        char bundle_buf[PATH_MAX];
        copy_str(bundle_buf, sizeof(bundle_buf), dirname(contents_copy)); /* .../<App>.app */

        char fw_dir[PATH_MAX];
        char fw_bin[PATH_MAX];
        snprintf(fw_dir, sizeof(fw_dir),
                 "%s/Frameworks/Chromium Embedded Framework.framework", contents_buf);
        snprintf(fw_bin, sizeof(fw_bin), "%s/Chromium Embedded Framework", fw_dir);
        void* h = dlopen(fw_bin, RTLD_LAZY | RTLD_LOCAL | RTLD_FIRST);
        if (h) {
            copy_str(resolved_fw_dir, fw_len, fw_dir);
            copy_str(resolved_bundle_dir, bundle_len, bundle_buf);
            return h;
        }
    }

    /* 3. Development fallback via APEXCODE_CEF_DIR. */
    const char* env_dir = getenv("APEXCODE_CEF_DIR");
    if (env_dir && *env_dir) {
        char fw_dir[PATH_MAX];
        char fw_bin[PATH_MAX];
        snprintf(fw_dir, sizeof(fw_dir),
                 "%s/Release/Chromium Embedded Framework.framework", env_dir);
        snprintf(fw_bin, sizeof(fw_bin), "%s/Chromium Embedded Framework", fw_dir);
        void* h = dlopen(fw_bin, RTLD_LAZY | RTLD_LOCAL | RTLD_FIRST);
        if (h) {
            copy_str(resolved_fw_dir, fw_len, fw_dir);
            return h;
        }
    }

    const char* dl_err = dlerror();
    copy_str(err_buf, err_len, dl_err ? dl_err : "Chromium Embedded Framework not found");
    return NULL;
}

void* cefhost_platform_get_sym(void* lib, const char* name) {
    if (!lib || !name) return NULL;
    return dlsym(lib, name);
}

char* cefhost_platform_pick_folder(const char* title) {
    __block char* result = NULL;
    NSString* nsTitle = (title && *title) ? [NSString stringWithUTF8String:title] : @"Select Folder";

    void (^showPanel)(void) = ^{
        @autoreleasepool {
            NSOpenPanel* panel = [NSOpenPanel openPanel];
            [panel setTitle:nsTitle];
            [panel setCanChooseFiles:NO];
            [panel setCanChooseDirectories:YES];
            [panel setAllowsMultipleSelection:NO];
            [panel setCanCreateDirectories:YES];
            NSInteger resp = [panel runModal];
            if (resp == NSModalResponseOK) {
                NSURL* url = [panel URL];
                if (url) {
                    const char* path = [[url path] UTF8String];
                    if (path && *path) {
                        result = strdup(path);
                    }
                }
            }
        }
    };

    if ([NSThread isMainThread]) {
        showPanel();
    } else {
        dispatch_sync(dispatch_get_main_queue(), showPanel);
    }
    return result;
}

/* -------------------------------------------------------------------------
 * Native NSView container for embedded Chromium tabs on macOS.
 *
 * Avoids CefWindow::AddOverlayView on macOS CEF 156, where CefOverlayViewHost
 * breaks BridgedContentView's -hitTest: on the parent CefNSWindow (causing it
 * to return BridgedContentView instead of RenderWidgetHostViewCocoa across the
 * entire window and swallowing all shell mouse input) and spawns a separate
 * child NativeWidgetMacNSWindow that steals keyWindow on set_visible(1).
 * ---------------------------------------------------------------------- */
@interface ApexEmbeddedHostView : NSView
@end

@implementation ApexEmbeddedHostView

- (BOOL)mouseDownCanMoveWindow {
    return NO;
}

- (BOOL)acceptsFirstMouse:(NSEvent*)event {
    (void)event;
    return YES;
}

- (NSView*)hitTest:(NSPoint)point {
    if ([self isHidden] || [self alphaValue] <= 0.01) {
        return nil;
    }
    if (!NSPointInRect(point, [self frame])) {
        return nil;
    }
    return [super hitTest:point];
}

- (void)setHidden:(BOOL)hidden {
    [super setHidden:hidden];
    for (NSView* sv in [self subviews]) {
        [sv setHidden:hidden];
    }
}

- (void)didAddSubview:(NSView*)subview {
    [super didAddSubview:subview];
    [subview setFrame:[self bounds]];
    [subview setAutoresizingMask:(NSViewWidthSizable | NSViewHeightSizable)];
    [subview setHidden:[self isHidden]];
}

@end

static NSWindow* resolve_nswindow(void* handle) {
    if (!handle) return nil;
    id obj = (__bridge id)handle;
    if ([obj isKindOfClass:[NSWindow class]]) {
        return (NSWindow*)obj;
    }
    if ([obj isKindOfClass:[NSView class]]) {
        return [(NSView*)obj window];
    }
    return nil;
}

/* Called on TID_UI, which is the main thread. */
void cefhost_platform_set_window_min_size(void* window_handle, int min_w, int min_h) {
    @autoreleasepool {
        NSWindow* win = resolve_nswindow(window_handle);
        if (win) [win setContentMinSize:NSMakeSize(min_w, min_h)];
    }
}

static BOOL view_is_inside_embedded_host(NSView* v) {
    NSView* cur = v;
    while (cur) {
        if ([cur isKindOfClass:[ApexEmbeddedHostView class]]) {
            return YES;
        }
        cur = [cur superview];
    }
    return NO;
}

static BOOL responder_is_inside_view(NSResponder* r, NSView* ancestor) {
    if (!r || !ancestor || ![r isKindOfClass:[NSView class]]) {
        return NO;
    }
    NSView* cur = (NSView*)r;
    while (cur) {
        if (cur == ancestor) {
            return YES;
        }
        cur = [cur superview];
    }
    return NO;
}

static NSView* find_shell_rwhv_in(NSView* root) {
    if (!root || [root isKindOfClass:[ApexEmbeddedHostView class]]) {
        return nil;
    }
    NSString* cls = NSStringFromClass([root class]);
    if (cls && [cls containsString:@"RenderWidgetHostView"]) {
        return root;
    }
    for (NSView* sv in [root subviews]) {
        NSView* found = find_shell_rwhv_in(sv);
        if (found) return found;
    }
    return nil;
}

static void restore_shell_first_responder(NSWindow* parentWin) {
    if (!parentWin) return;
    NSView* rwhv = find_shell_rwhv_in([parentWin contentView]);
    if (rwhv && [parentWin firstResponder] != rwhv) {
        [parentWin makeFirstResponder:rwhv];
    }
}

static NSRect primary_screen_frame(void) {
    NSArray<NSScreen*>* screens = [NSScreen screens];
    if ([screens count] > 0) {
        return [[screens firstObject] frame];
    }
    NSScreen* main = [NSScreen mainScreen];
    return main ? [main frame] : NSZeroRect;
}

static NSRect top_left_to_appkit_rect(NSView* parentContent, int x, int y, int w, int h) {
    NSRect cb = parentContent ? [parentContent bounds] : NSZeroRect;
    CGFloat fw = w > 0 ? (CGFloat)w : 1.0;
    CGFloat fh = h > 0 ? (CGFloat)h : 1.0;
    CGFloat fy = cb.size.height - (CGFloat)y - fh;
    return NSMakeRect((CGFloat)x, fy, fw, fh);
}

void* cefhost_platform_create_embedded_container(void* parent_window_handle,
                                                 int x,
                                                 int y,
                                                 int w,
                                                 int h,
                                                 int visible) {
    __block void* out = NULL;
    void (^create)(void) = ^{
        @autoreleasepool {
            NSWindow* parentWin = resolve_nswindow(parent_window_handle);
            NSView* parentContent = parentWin ? [parentWin contentView] : nil;
            if (!parentContent) return;

            NSRect frame = top_left_to_appkit_rect(parentContent, x, y, w > 0 ? w : 1, h > 0 ? h : 1);
            ApexEmbeddedHostView* container = [[ApexEmbeddedHostView alloc] initWithFrame:frame];
            [container setWantsLayer:YES];
            if ([container respondsToSelector:@selector(setClipsToBounds:)]) {
                [container setClipsToBounds:YES];
            }
            if ([container layer]) {
                [[container layer] setMasksToBounds:YES];
            }
            [container setAutoresizingMask:(NSViewMaxXMargin | NSViewMinYMargin)];
            [container setHidden:(visible ? NO : YES)];
            [parentContent addSubview:container positioned:NSWindowAbove relativeTo:nil];
#if __has_feature(objc_arc)
            out = (void*)CFBridgingRetain(container);
#else
            /* alloc/init already yields +1 retained ownership transferred to native_container. */
            out = (void*)container;
#endif
        }
    };
    if ([NSThread isMainThread]) {
        create();
    } else {
        dispatch_sync(dispatch_get_main_queue(), create);
    }
    return out;
}

void cefhost_platform_update_embedded_container(void* container_handle,
                                                void* parent_window_handle,
                                                void* embedded_view_handle,
                                                int x,
                                                int y,
                                                int w,
                                                int h,
                                                int visible,
                                                int preserve_shell_focus) {
    if (!container_handle) return;
    void (^update)(void) = ^{
        @autoreleasepool {
            ApexEmbeddedHostView* container = (__bridge ApexEmbeddedHostView*)container_handle;
            NSWindow* parentWin = resolve_nswindow(parent_window_handle);
            NSView* parentContent = parentWin ? [parentWin contentView] : [container superview];
            if (!parentWin && parentContent) {
                parentWin = [parentContent window];
            }
            if (parentContent) {
                if ([container superview] != parentContent) {
                    [container removeFromSuperview];
                    [parentContent addSubview:container positioned:NSWindowAbove relativeTo:nil];
                } else if (visible && [[parentContent subviews] lastObject] != container) {
                    [parentContent addSubview:container positioned:NSWindowAbove relativeTo:nil];
                }
            }

            if (w > 0 && h > 0 && parentContent) {
                NSRect targetFrame = top_left_to_appkit_rect(parentContent, x, y, w, h);
                if (!NSEqualRects([container frame], targetFrame)) {
                    [container setFrame:targetFrame];
                }
            }

            NSRect bounds = [container bounds];
            if (embedded_view_handle) {
                id obj = (__bridge id)embedded_view_handle;
                if ([obj isKindOfClass:[NSView class]]) {
                    NSView* embView = (NSView*)obj;
                    if ([embView superview] == container) {
                        if (!NSEqualRects([embView frame], bounds)) {
                            [embView setFrame:bounds];
                        }
                        [embView setHidden:(visible ? NO : YES)];
                    }
                }
            }
            for (NSView* sv in [container subviews]) {
                if (!NSEqualRects([sv frame], bounds)) {
                    [sv setFrame:bounds];
                }
                [sv setHidden:(visible ? NO : YES)];
            }

            if (!visible && parentWin && responder_is_inside_view([parentWin firstResponder], container)) {
                restore_shell_first_responder(parentWin);
            }

            [container setHidden:(visible ? NO : YES)];

            if (visible && preserve_shell_focus && parentWin &&
                responder_is_inside_view([parentWin firstResponder], container)) {
                restore_shell_first_responder(parentWin);
            }
        }
    };
    if ([NSThread isMainThread]) {
        update();
    } else {
        dispatch_sync(dispatch_get_main_queue(), update);
    }
}

void cefhost_platform_destroy_embedded_container(void* container_handle,
                                                 void* embedded_view_handle) {
    if (!container_handle) return;
    void (^destroy)(void) = ^{
        @autoreleasepool {
#if __has_feature(objc_arc)
            ApexEmbeddedHostView* container = (ApexEmbeddedHostView*)CFBridgingRelease(container_handle);
#else
            ApexEmbeddedHostView* container = (ApexEmbeddedHostView*)container_handle;
#endif
            NSWindow* parentWin = [container window];
            if (parentWin && responder_is_inside_view([parentWin firstResponder], container)) {
                restore_shell_first_responder(parentWin);
            }
            [container setHidden:YES];
            if (embedded_view_handle) {
                id obj = (__bridge id)embedded_view_handle;
                if ([obj isKindOfClass:[NSView class]]) {
                    NSView* embView = (NSView*)obj;
                    if ([embView superview] == container) {
                        [embView removeFromSuperview];
                    }
                }
            }
            NSArray* subs = [[container subviews] copy];
            for (NSView* sv in subs) {
                [sv removeFromSuperview];
            }
#if !__has_feature(objc_arc)
            [subs release];
#endif
            [container removeFromSuperview];
#if !__has_feature(objc_arc)
            [container release];
#endif
        }
    };
    if ([NSThread isMainThread]) {
        destroy();
    } else {
        dispatch_sync(dispatch_get_main_queue(), destroy);
    }
}

void cefhost_platform_focus_shell_view(void* parent_window_handle) {
    void (^focus)(void) = ^{
        @autoreleasepool {
            NSWindow* parentWin = resolve_nswindow(parent_window_handle);
            if (!parentWin) return;
            restore_shell_first_responder(parentWin);
        }
    };
    if ([NSThread isMainThread]) {
        focus();
    } else {
        dispatch_sync(dispatch_get_main_queue(), focus);
    }
}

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
                                             int* out_has_focus) {
    if (!container_handle) return 0;
    __block int ok = 0;
    void (^query)(void) = ^{
        @autoreleasepool {
            ApexEmbeddedHostView* container = (__bridge ApexEmbeddedHostView*)container_handle;
            NSWindow* parentWin = resolve_nswindow(parent_window_handle) ?: [container window];
            NSView* parentContent = parentWin ? [parentWin contentView] : [container superview];
            BOOL attached = ([container superview] != nil);
            BOOL vis = attached && ![container isHidden];
            BOOL drawn = vis && parentWin && [parentWin isVisible];
            NSRect f = [container frame];
            NSRect cb = parentContent ? [parentContent bounds] : NSZeroRect;
            int relX = (int)llround(f.origin.x);
            int relY = (int)llround(cb.size.height - (f.origin.y + f.size.height));
            int relW = (int)llround(f.size.width);
            int relH = (int)llround(f.size.height);

            int sx = 0, sy = 0, sw = relW, sh = relH;
            if (parentWin && parentContent) {
                NSRect winRect = [container convertRect:[container bounds] toView:nil];
                NSRect screenRect = [parentWin convertRectToScreen:winRect];
                NSRect scrFrame = primary_screen_frame();
                sx = (int)llround(screenRect.origin.x);
                sy = (int)llround(scrFrame.size.height - (screenRect.origin.y + screenRect.size.height));
                sw = (int)llround(screenRect.size.width);
                sh = (int)llround(screenRect.size.height);
            }

            BOOL hasFocus = parentWin && responder_is_inside_view([parentWin firstResponder], container);
            if (out_valid) *out_valid = attached ? 1 : 0;
            if (out_visible) *out_visible = vis ? 1 : 0;
            if (out_drawn) *out_drawn = drawn ? 1 : 0;
            if (out_x) *out_x = relX;
            if (out_y) *out_y = relY;
            if (out_w) *out_w = relW;
            if (out_h) *out_h = relH;
            if (out_sx) *out_sx = sx;
            if (out_sy) *out_sy = sy;
            if (out_sw) *out_sw = sw;
            if (out_sh) *out_sh = sh;
            if (out_has_focus) *out_has_focus = hasFocus ? 1 : 0;
            ok = 1;
        }
    };
    if ([NSThread isMainThread]) {
        query();
    } else {
        dispatch_sync(dispatch_get_main_queue(), query);
    }
    return ok;
}

static NSDictionary* rect_to_dict(NSRect r) {
    return @{
        @"x": @((int)llround(r.origin.x)),
        @"y": @((int)llround(r.origin.y)),
        @"width": @((int)llround(r.size.width)),
        @"height": @((int)llround(r.size.height))
    };
}

static NSDictionary* describe_nswindow(NSWindow* win) {
    if (!win) return @{};
    NSRect frame = [win frame];
    NSRect contentRect = [win contentRectForFrameRect:frame];
    NSResponder* fr = [win firstResponder];
    NSString* frClass = fr ? NSStringFromClass([fr class]) : @"";
    NSString* frPtr = fr ? [NSString stringWithFormat:@"%p", fr] : @"";
    NSView* cv = [win contentView];
    NSMutableArray* subviewsArr = [NSMutableArray array];
    if (cv) {
        for (NSView* sv in [cv subviews]) {
            [subviewsArr addObject:@{
                @"class": NSStringFromClass([sv class]) ?: @"",
                @"ptr": [NSString stringWithFormat:@"%p", sv],
                @"frame": rect_to_dict([sv frame]),
                @"hidden": @([sv isHidden])
            }];
        }
    }
    NSMutableArray* childPtrs = [NSMutableArray array];
    for (NSWindow* cw in [win childWindows]) {
        [childPtrs addObject:[NSString stringWithFormat:@"%p", cw]];
    }
    NSWindow* parent = [win parentWindow];
    NSRect screenFrame = primary_screen_frame();
    /* Convert AppKit bottom-left screen origin to top-left DIP screen coordinates for easy comparison with CEF. */
    double topLeftY = screenFrame.size.height - (frame.origin.y + frame.size.height);
    return @{
        @"ptr": [NSString stringWithFormat:@"%p", win],
        @"class": NSStringFromClass([win class]) ?: @"",
        @"windowNumber": @([win windowNumber]),
        @"title": [win title] ?: @"",
        @"frame": rect_to_dict(frame),
        @"frameTopLeft": @{
            @"x": @((int)llround(frame.origin.x)),
            @"y": @((int)llround(topLeftY)),
            @"width": @((int)llround(frame.size.width)),
            @"height": @((int)llround(frame.size.height))
        },
        @"contentRect": rect_to_dict(contentRect),
        @"backingScaleFactor": @([win backingScaleFactor]),
        @"styleMask": @((unsigned long long)[win styleMask]),
        @"level": @((long long)[win level]),
        @"alphaValue": @([win alphaValue]),
        @"isVisible": @([win isVisible]),
        @"isOnActiveSpace": @([win isOnActiveSpace]),
        @"isKeyWindow": @([win isKeyWindow]),
        @"isMainWindow": @([win isMainWindow]),
        @"canBecomeKeyWindow": @([win canBecomeKeyWindow]),
        @"canBecomeMainWindow": @([win canBecomeMainWindow]),
        @"ignoresMouseEvents": @([win ignoresMouseEvents]),
        @"acceptsMouseMovedEvents": @([win acceptsMouseMovedEvents]),
        @"hidesOnDeactivate": @([win hidesOnDeactivate]),
        @"firstResponderClass": frClass,
        @"firstResponderPtr": frPtr,
        @"parentWindowPtr": parent ? [NSString stringWithFormat:@"%p", parent] : @"",
        @"childWindowPtrs": childPtrs,
        @"childWindowCount": @([[win childWindows] count]),
        @"contentViewClass": cv ? (NSStringFromClass([cv class]) ?: @"") : @"",
        @"contentViewFrame": cv ? rect_to_dict([cv frame]) : @{},
        @"subviews": subviewsArr
    };
}

char* cefhost_platform_inspect_window(void* native_window_handle, void* embedded_browser_handle) {
    __block char* result = NULL;
    void (^inspect)(void) = ^{
        @autoreleasepool {
            NSWindow* parentWin = resolve_nswindow(native_window_handle);
            NSWindow* embWin = resolve_nswindow(embedded_browser_handle);
            NSWindow* keyWin = [NSApp keyWindow];
            NSWindow* mainWin = [NSApp mainWindow];

            NSMutableArray* allWins = [NSMutableArray array];
            for (NSWindow* w in [NSApp windows]) {
                [allWins addObject:describe_nswindow(w)];
            }

            NSMutableArray* childWins = [NSMutableArray array];
            if (parentWin) {
                for (NSWindow* cw in [parentWin childWindows]) {
                    [childWins addObject:describe_nswindow(cw)];
                }
            }

            NSDictionary* payload = @{
                @"os": @"darwin",
                @"appIsActive": @([NSApp isActive]),
                @"activationPolicy": @((long long)[NSApp activationPolicy]),
                @"keyWindowPtr": keyWin ? [NSString stringWithFormat:@"%p", keyWin] : @"",
                @"mainWindowPtr": mainWin ? [NSString stringWithFormat:@"%p", mainWin] : @"",
                @"parentWindow": parentWin ? describe_nswindow(parentWin) : [NSNull null],
                @"embeddedBrowserWindow": embWin ? describe_nswindow(embWin) : [NSNull null],
                @"embeddedSameWindowAsParent": @(parentWin != nil && embWin != nil && parentWin == embWin),
                @"childWindows": childWins,
                @"allAppWindows": allWins
            };

            NSError* err = nil;
            NSData* data = [NSJSONSerialization dataWithJSONObject:payload options:0 error:&err];
            if (data && !err) {
                NSString* s = [[NSString alloc] initWithData:data encoding:NSUTF8StringEncoding];
                if (s) {
                    const char* utf8 = [s UTF8String];
                    if (utf8) {
                        result = strdup(utf8);
                    }
                }
            }
        }
    };

    if ([NSThread isMainThread]) {
        inspect();
    } else {
        dispatch_sync(dispatch_get_main_queue(), inspect);
    }
    return result;
}

static unsigned short mac_keycode_for_char(unichar ch) {
    switch (ch) {
        case 'a': case 'A': return 0;
        case 's': case 'S': return 1;
        case 'd': case 'D': return 2;
        case 'f': case 'F': return 3;
        case 'h': case 'H': return 4;
        case 'g': case 'G': return 5;
        case 'z': case 'Z': return 6;
        case 'x': case 'X': return 7;
        case 'c': case 'C': return 8;
        case 'v': case 'V': return 9;
        case 'b': case 'B': return 11;
        case 'q': case 'Q': return 12;
        case 'w': case 'W': return 13;
        case 'e': case 'E': return 14;
        case 'r': case 'R': return 15;
        case 'y': case 'Y': return 16;
        case 't': case 'T': return 17;
        case '1': return 18;
        case '2': return 19;
        case '3': return 20;
        case '4': return 21;
        case '6': return 22;
        case '5': return 23;
        case '9': return 25;
        case '7': return 26;
        case '8': return 28;
        case '0': return 29;
        case 'o': case 'O': return 31;
        case 'u': case 'U': return 32;
        case 'i': case 'I': return 34;
        case 'p': case 'P': return 35;
        case '\r': case '\n': return 36;
        case 'l': case 'L': return 37;
        case 'j': case 'J': return 38;
        case 'k': case 'K': return 40;
        case 'n': case 'N': return 45;
        case 'm': case 'M': return 46;
        case ' ': return 49;
        default: return 0;
    }
}

char* cefhost_platform_dispatch_test_input(void* parent_window_handle,
                                           void* embedded_browser_handle,
                                           const char* kind,
                                           int x,
                                           int y,
                                           const char* text) {
    __block char* result = NULL;
    NSString* kindStr = kind ? [NSString stringWithUTF8String:kind] : @"";
    NSString* textStr = text ? [NSString stringWithUTF8String:text] : @"";

    void (^run)(void) = ^{
        @autoreleasepool {
            NSWindow* parentWin = resolve_nswindow(parent_window_handle);
            NSWindow* embWin = resolve_nswindow(embedded_browser_handle);
            NSMutableDictionary* info = [NSMutableDictionary dictionary];
            info[@"kind"] = kindStr;

            if (!parentWin) {
                info[@"error"] = @"parentWindow is nil";
            } else if ([kindStr isEqualToString:@"click"]) {
                /* (x, y) are top-left DIP coordinates relative to parentWin frame.
                 * Determine which NSWindow (child overlay vs parent) covers that point,
                 * exactly like macOS WindowServer hit-testing! */
                NSRect pFrame = [parentWin frame];
                NSPoint screenPt = NSMakePoint(pFrame.origin.x + x,
                                               pFrame.origin.y + pFrame.size.height - y);
                NSWindow* targetWin = parentWin;
                for (NSWindow* cw in [[parentWin childWindows] reverseObjectEnumerator]) {
                    if ([cw isVisible] && [cw alphaValue] > 0.01 && ![cw ignoresMouseEvents]) {
                        if (NSPointInRect(screenPt, [cw frame])) {
                            targetWin = cw;
                            break;
                        }
                    }
                }
                NSRect tFrame = [targetWin frame];
                NSPoint localPt = NSMakePoint(screenPt.x - tFrame.origin.x,
                                              screenPt.y - tFrame.origin.y);
                NSInteger hitWinNum = [NSWindow windowNumberAtPoint:screenPt belowWindowWithWindowNumber:0];
                NSView* contentView = [targetWin contentView];
                NSPoint superPt = [contentView convertPoint:localPt toView:[contentView superview]];
                NSView* hitView = [contentView hitTest:superPt];
                NSView* themeHit = [[[targetWin contentView] superview] hitTest:localPt];
                NSString* wcvHit = @"none";
                for (NSView* sv in [contentView subviews]) {
                    if ([NSStringFromClass([sv class]) containsString:@"WebContentsView"]) {
                        NSView* h = [sv hitTest:localPt];
                        wcvHit = h ? (NSStringFromClass([h class]) ?: @"") : @"nil";
                    }
                }
                NSTimeInterval ts = [[NSProcessInfo processInfo] systemUptime];
                NSEvent* down = [NSEvent mouseEventWithType:NSEventTypeLeftMouseDown
                                                   location:localPt
                                              modifierFlags:0
                                                  timestamp:ts
                                               windowNumber:[targetWin windowNumber]
                                                    context:nil
                                                eventNumber:1
                                                 clickCount:1
                                                   pressure:1.0];
                NSEvent* up = [NSEvent mouseEventWithType:NSEventTypeLeftMouseUp
                                                 location:localPt
                                            modifierFlags:0
                                                timestamp:ts + 0.01
                                             windowNumber:[targetWin windowNumber]
                                                  context:nil
                                              eventNumber:2
                                               clickCount:1
                                                 pressure:0.0];
                if ([NSApp isActive]) {
                    [NSApp sendEvent:down];
                    [NSApp sendEvent:up];
                } else {
                    [targetWin sendEvent:down];
                    [targetWin sendEvent:up];
                }

                info[@"screenPt"] = @{@"x": @((int)llround(screenPt.x)), @"y": @((int)llround(screenPt.y))};
                info[@"localPt"] = @{@"x": @((int)llround(localPt.x)), @"y": @((int)llround(localPt.y))};
                info[@"hitViewClass"] = hitView ? (NSStringFromClass([hitView class]) ?: @"") : @"nil";
                info[@"themeHitClass"] = themeHit ? (NSStringFromClass([themeHit class]) ?: @"") : @"nil";
                info[@"wcvHitClass"] = wcvHit;
                info[@"contentViewSuperClass"] = [contentView superview] ? (NSStringFromClass([[contentView superview] class]) ?: @"") : @"nil";
                info[@"contentViewFrame"] = rect_to_dict([contentView frame]);
                info[@"targetWindowClass"] = NSStringFromClass([targetWin class]) ?: @"";
                info[@"targetWindowPtr"] = [NSString stringWithFormat:@"%p", targetWin];
                BOOL hitInsideEmbedded = (targetWin != parentWin) || view_is_inside_embedded_host(hitView);
                info[@"targetIsOverlay"] = @(hitInsideEmbedded);
                info[@"targetWindowNumber"] = @([targetWin windowNumber]);
                info[@"windowServerHitNumber"] = @(hitWinNum);
                info[@"parentIsKeyAfter"] = @([parentWin isKeyWindow]);
                BOOL ovKeyAfter = (embWin && embWin != parentWin && [embWin isKeyWindow]) ? YES : NO;
                info[@"overlayIsKeyAfter"] = @(ovKeyAfter);
                NSResponder* frAfter = [parentWin firstResponder];
                info[@"firstResponderClassAfter"] = frAfter ? (NSStringFromClass([frAfter class]) ?: @"") : @"";
                BOOL frIsOverlay = ([frAfter isKindOfClass:[NSView class]] && view_is_inside_embedded_host((NSView*)frAfter)) ? YES : NO;
                info[@"firstResponderIsOverlayAfter"] = @(frIsOverlay);
                info[@"keyWindowPtrAfter"] = [NSApp keyWindow] ? [NSString stringWithFormat:@"%p", [NSApp keyWindow]] : @"";
            } else if ([kindStr isEqualToString:@"type"]) {
                NSWindow* targetWin = [NSApp keyWindow];
                if (!targetWin) {
                    targetWin = parentWin;
                }
                if ([textStr isEqualToString:@"__overlay__"] && embWin) {
                    targetWin = embWin;
                }
                NSTimeInterval ts = [[NSProcessInfo processInfo] systemUptime];
                for (NSUInteger i = 0; i < [textStr length]; i++) {
                    unichar ch = [textStr characterAtIndex:i];
                    NSString* s = [NSString stringWithCharacters:&ch length:1];
                    unsigned short kc = mac_keycode_for_char(ch);
                    NSEvent* kd = [NSEvent keyEventWithType:NSEventTypeKeyDown
                                                   location:NSZeroPoint
                                              modifierFlags:0
                                                  timestamp:ts + i * 0.01
                                               windowNumber:[targetWin windowNumber]
                                                    context:nil
                                                 characters:s
                                charactersIgnoringModifiers:s
                                                  isARepeat:NO
                                                    keyCode:kc];
                    NSEvent* ku = [NSEvent keyEventWithType:NSEventTypeKeyUp
                                                   location:NSZeroPoint
                                              modifierFlags:0
                                                  timestamp:ts + i * 0.01 + 0.005
                                               windowNumber:[targetWin windowNumber]
                                                    context:nil
                                                 characters:s
                                charactersIgnoringModifiers:s
                                                  isARepeat:NO
                                                    keyCode:kc];
                    if ([NSApp isActive]) {
                        [NSApp sendEvent:kd];
                        [NSApp sendEvent:ku];
                    } else {
                        [targetWin sendEvent:kd];
                        [targetWin sendEvent:ku];
                    }
                }
                NSResponder* fr = [targetWin firstResponder];
                BOOL frOverlay = (targetWin != parentWin) || ([fr isKindOfClass:[NSView class]] && view_is_inside_embedded_host((NSView*)fr));
                info[@"typed"] = textStr;
                info[@"targetWindowClass"] = NSStringFromClass([targetWin class]) ?: @"";
                info[@"targetWindowPtr"] = [NSString stringWithFormat:@"%p", targetWin];
                info[@"targetIsOverlay"] = @(frOverlay);
                info[@"firstResponderClass"] = fr ? (NSStringFromClass([fr class]) ?: @"") : @"";
                info[@"keyWindowPtr"] = [NSApp keyWindow] ? [NSString stringWithFormat:@"%p", [NSApp keyWindow]] : @"";
            } else if ([kindStr isEqualToString:@"test_activate"]) {
                const char* allow = getenv("APEXCODE_TEST_ALLOW_ACTIVATE");
                if (allow && strcmp(allow, "1") == 0) {
                    NSRunningApplication* prev = [[NSWorkspace sharedWorkspace] frontmostApplication];
                    info[@"prevAppPid"] = prev ? @([prev processIdentifier]) : @(0);
                    info[@"prevAppBundleId"] = prev.bundleIdentifier ?: @"";
                    [[NSRunningApplication currentApplication] activateWithOptions:NSApplicationActivateIgnoringOtherApps];
                    [parentWin makeKeyAndOrderFront:nil];
                    info[@"appIsActive"] = @([NSApp isActive]);
                    info[@"parentIsKey"] = @([parentWin isKeyWindow]);
                    info[@"overlayIsKey"] = @(embWin ? [embWin isKeyWindow] : NO);
                } else {
                    info[@"error"] = @"APEXCODE_TEST_ALLOW_ACTIVATE not set";
                }
            } else if ([kindStr isEqualToString:@"test_restore_pid"]) {
                const char* allow = getenv("APEXCODE_TEST_ALLOW_ACTIVATE");
                if (allow && strcmp(allow, "1") == 0 && x > 0) {
                    NSRunningApplication* app = [NSRunningApplication runningApplicationWithProcessIdentifier:(pid_t)x];
                    if (app) {
                        [app activateWithOptions:NSApplicationActivateIgnoringOtherApps];
                    }
                    info[@"restoredPid"] = @(x);
                }
            } else if ([kindStr isEqualToString:@"make_parent_key"]) {
                [parentWin makeKeyWindow];
                info[@"parentIsKey"] = @([parentWin isKeyWindow]);
                info[@"overlayIsKey"] = @(embWin ? [embWin isKeyWindow] : NO);
                info[@"keyWindowPtr"] = [NSApp keyWindow] ? [NSString stringWithFormat:@"%p", [NSApp keyWindow]] : @"";
            } else if ([kindStr isEqualToString:@"make_overlay_key"]) {
                if (embWin) [embWin makeKeyWindow];
                info[@"parentIsKey"] = @([parentWin isKeyWindow]);
                info[@"overlayIsKey"] = @(embWin ? [embWin isKeyWindow] : NO);
                info[@"keyWindowPtr"] = [NSApp keyWindow] ? [NSString stringWithFormat:@"%p", [NSApp keyWindow]] : @"";
            } else {
                info[@"error"] = @"unknown kind";
            }

            NSError* err = nil;
            NSData* data = [NSJSONSerialization dataWithJSONObject:info options:0 error:&err];
            if (data && !err) {
                NSString* s = [[NSString alloc] initWithData:data encoding:NSUTF8StringEncoding];
                if (s && [s UTF8String]) {
                    result = strdup([s UTF8String]);
                }
            }
        }
    };

    if ([NSThread isMainThread]) {
        run();
    } else {
        dispatch_sync(dispatch_get_main_queue(), run);
    }
    return result;
}
