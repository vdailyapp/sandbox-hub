// Only stdin, a private AF_UNIX socket pair inherited from the Hub, can
// transfer file descriptors. Each stream gets its own bounded relay.
#include <errno.h>
#include <poll.h>
#include <stdint.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/uio.h>
#include <unistd.h>

static inline int receive_channel(int *stream) {
    uint8_t tag;
    struct iovec data = { .iov_base = &tag, .iov_len = 1 };
    union { struct cmsghdr hdr; unsigned char buf[CMSG_SPACE(sizeof(int))]; } control;
    struct msghdr msg = { .msg_iov = &data, .msg_iovlen = 1,
        .msg_control = &control, .msg_controllen = sizeof(control) };
    if (recvmsg(STDIN_FILENO, &msg, 0) != 1 || tag > 4 || (msg.msg_flags & MSG_CTRUNC))
        return -1;
    struct cmsghdr *h = CMSG_FIRSTHDR(&msg);
    if (!h || h->cmsg_level != SOL_SOCKET || h->cmsg_type != SCM_RIGHTS ||
        h->cmsg_len != CMSG_LEN(sizeof(int)))
        return -1;
    memcpy(stream, CMSG_DATA(h), sizeof(int));
    return 5000 + tag;
}

static inline int channel_wait(int fd, short events) {
    struct pollfd p = { .fd = fd, .events = events };
    int n;
    do { n = poll(&p, 1, -1); } while (n < 0 && errno == EINTR);
    return n > 0 && (p.revents & events);
}

static inline void relay_channel(int src, int dst) {
    unsigned char buf[65536];
    while (channel_wait(src, POLLIN)) {
        ssize_t n = read(src, buf, sizeof(buf));
        if (n < 0 && (errno == EINTR || errno == EAGAIN)) continue;
        if (n <= 0) break;
        for (ssize_t pos = 0; pos < n;) {
            if (!channel_wait(dst, POLLOUT)) goto done;
            ssize_t m = write(dst, buf + pos, n - pos);
            if (m < 0 && (errno == EINTR || errno == EAGAIN)) continue;
            if (m <= 0) goto done;
            pos += m;
        }
    }
done:
    shutdown(dst, SHUT_WR);
    shutdown(src, SHUT_RD);
}
