// fake_external: an image other than the wrapper that implements the async waits on a MetalOld command buffer class
// itself, as a capture or validation layer could. Built as its own dylib by tests/test_shim.py, outside the folder of
// MetalOld.dylib and the wrapper: the shim must keep these methods, since their code is not the wrapper's.
// usage: dlopen it, then fake_external_install(CLASS_NAME) -> number of methods added (2); fake_external_calls().
#import <Foundation/Foundation.h>
#import <objc/runtime.h>

static int calls;
static void external_wait(id self, SEL _cmd, void (^block)(id)) { (void)_cmd; calls++; if (block) block(self); }

__attribute__((visibility("default"))) int fake_external_install(const char *name) {
    Class cls = objc_getClass(name);
    if (!cls) return 0;
    int added = 0;
    added += class_addMethod(cls, sel_registerName("__waitUntilCompletedAsync:"), (IMP)external_wait, "v24@0:8@?16");
    added += class_addMethod(cls, sel_registerName("__waitUntilScheduledAsync:"), (IMP)external_wait, "v24@0:8@?16");
    return added;
}

__attribute__((visibility("default"))) int fake_external_calls(void) { return calls; }
