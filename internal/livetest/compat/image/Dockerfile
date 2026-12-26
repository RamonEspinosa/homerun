# One slow step that stays the same, and one that every run changes.
FROM alpine:3.22 AS small
RUN uname -m > /arch
FROM small
RUN apk add --no-cache build-base python3
ARG RUN
RUN echo "built in run $RUN" > /built
CMD ["cat", "/built"]
