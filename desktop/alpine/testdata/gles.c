// Offscreen GLES2 shader and draw smoke test for the packaged virgl driver.
#include <EGL/egl.h>
#include <GLES2/gl2.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>

int main(void) {
    EGLDisplay d = eglGetDisplay(EGL_DEFAULT_DISPLAY);
    EGLint n;
    EGLConfig cfg;
    const EGLint attr[] = {EGL_SURFACE_TYPE, EGL_PBUFFER_BIT, EGL_RENDERABLE_TYPE, EGL_OPENGL_ES2_BIT,
                           EGL_RED_SIZE, 8, EGL_GREEN_SIZE, 8, EGL_BLUE_SIZE, 8, EGL_NONE};
    if (!eglInitialize(d, NULL, NULL) || !eglBindAPI(EGL_OPENGL_ES_API) ||
        !eglChooseConfig(d, attr, &cfg, 1, &n) || !n) return 1;
    EGLContext ctx = eglCreateContext(d, cfg, EGL_NO_CONTEXT,
                                      (EGLint[]){EGL_CONTEXT_CLIENT_VERSION, 2, EGL_NONE});
    EGLSurface surf = eglCreatePbufferSurface(d, cfg, (EGLint[]){EGL_WIDTH, 4, EGL_HEIGHT, 4, EGL_NONE});
    if (!eglMakeCurrent(d, surf, surf, ctx)) return 2;
    const char *name = (const char *)glGetString(GL_RENDERER);
    if (!name || !strstr(name, "virgl")) return 3;
    GLuint prog = glCreateProgram();
    const char *source[] = {
        "attribute vec2 p; void main(){gl_Position=vec4(p,0.,1.);}",
        "precision mediump float; void main(){gl_FragColor=vec4(1.,0.,0.,1.);}"
    };
    for (int i = 0; i < 2; i++) {
        GLuint sh = glCreateShader(i ? GL_FRAGMENT_SHADER : GL_VERTEX_SHADER);
        glShaderSource(sh, 1, &source[i], NULL);
        glCompileShader(sh);
        GLint ok;
        glGetShaderiv(sh, GL_COMPILE_STATUS, &ok);
        if (!ok) return 4;
        glAttachShader(prog, sh);
        glDeleteShader(sh);
    }
    glBindAttribLocation(prog, 0, "p");
    glLinkProgram(prog);
    GLint linked;
    glGetProgramiv(prog, GL_LINK_STATUS, &linked);
    if (!linked) return 5;
    glUseProgram(prog);
    const GLfloat vertex[] = {-1, -1, 3, -1, -1, 3};
    glVertexAttribPointer(0, 2, GL_FLOAT, GL_FALSE, 0, vertex);
    glEnableVertexAttribArray(0);
    glDrawArrays(GL_TRIANGLES, 0, 3);
    uint8_t px[16 * 4];
    glReadPixels(0, 0, 4, 4, GL_RGBA, GL_UNSIGNED_BYTE, px);
    if (glGetError() != GL_NO_ERROR) return 6;
    for (int i = 0; i < 16; i++)
        if (memcmp(px + i * 4, (uint8_t[]){255, 0, 0, 255}, 4)) return 7;
    printf("%s: 16 GLES pixels verified\n", name);
    eglTerminate(d);
    return 0;
}
